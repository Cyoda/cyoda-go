package sidecar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// CallerCheck decides from the callout token whether the caller may give this
// compute node work. The token is empty unless the caller sent exactly one. An
// error that matches auth.ErrKeysUnavailable says that the check was not
// possible. No error carries a part of the token.
type CallerCheck func(token string) error

// TokenCheck accepts a caller whose callout token is signed by a key of keys
// and is meant for audience, which is this compute node's URL, and tenant.
func TokenCheck(keys auth.KeySource, audience string, tenant spi.TenantID) CallerCheck {
	return func(token string) error {
		if token == "" {
			return errors.New("the caller did not send one callout token")
		}
		return auth.VerifyCalloutToken(token, keys, audience, tenant)
	}
}

// AnyCaller accepts every caller.
func AnyCaller(string) error { return nil }

// Callouts is the CalloutService of an application. A server for it needs
// grpc.MaxRecvMsgSize(calloutstream.MaxMessage).
type Callouts struct {
	cyodapb.UnimplementedCalloutServiceServer
	app      *Application
	streams  *Streams
	check    CallerCheck
	draining atomic.Bool
}

// NewCallouts returns the service that gives the callouts of callers that pass
// check to app. While the application works on a callout that carries a pass,
// its stream is in streams.
func NewCallouts(app *Application, streams *Streams, check CallerCheck) *Callouts {
	return &Callouts{app: app, streams: streams, check: check}
}

// Drain makes the service refuse new streams. It returns at once; the open
// streams go on until their callouts end, and stopping the gRPC server
// gracefully waits for them.
func (c *Callouts) Drain() { c.draining.Store(true) }

// closed reports whether the service takes no new stream: it is draining, or
// the application is gone.
func (c *Callouts) closed() bool {
	select {
	case <-c.app.Refused():
		return true
	default:
		return c.draining.Load()
	}
}

// Callout serves one try of a callout.
func (c *Callouts) Callout(stream cyodapb.CalloutService_CalloutServer) error {
	if err := c.checkCaller(stream.Context()); err != nil {
		return err
	}
	if c.closed() {
		return status.Error(codes.Unavailable, "the compute node takes no new callouts")
	}

	out := &sender{stream: stream}
	defer out.end()
	if err := out.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}}); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	work := first.GetWork()
	if _, known := responseTypes[work.GetType()]; !known {
		return status.Error(codes.InvalidArgument, "the first frame is not a callout of a known type")
	}
	return c.run(stream, out, work)
}

func (c *Callouts) checkCaller(ctx context.Context) error {
	var token string
	if sent := metadata.ValueFromIncomingContext(ctx, calloutstream.TokenKey); len(sent) == 1 {
		token = sent[0]
	}
	err := c.check(token)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, auth.ErrKeysUnavailable):
		slog.Error("cannot check the caller of a callout", "pkg", "sidecar", "err", err)
		return status.Error(codes.Unavailable, "the compute node cannot check the callout token now")
	default:
		slog.Warn("caller of a callout refused", "pkg", "sidecar", "err", err)
		return status.Error(codes.Unauthenticated, "callout token refused")
	}
}

// run gives work to the application and answers the stream. It returns when the
// application is done or the caller gives up, and cancels the request to the
// application in the second case.
func (c *Callouts) run(stream cyodapb.CalloutService_CalloutServer, out *sender, work *cepb.CloudEvent) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	var conn *calloutstream.Conn // nil if the callout has no callbacks
	pass := internalgrpc.TxTokenFromCloudEvent(work)
	if pass != "" {
		conn = calloutstream.New(func(p []byte) error {
			return out.send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}})
		})
		// Closed here and not by the receive loop, which may be waiting in Feed.
		defer conn.Close()
	}
	received := make(chan error, 1)
	go func() { received <- receive(stream, conn) }()

	endCallbacks := func() {}
	if pass != "" {
		inner, err := newInnerClient(ctx, conn)
		if err != nil {
			return err
		}
		remove := c.streams.add(pass, inner)
		endCallbacks = func() {
			remove()
			inner.Close()
		}
	}
	defer endCallbacks()

	done := make(chan *cyodapb.CalloutFrame, 1)
	go func() { done <- c.app.Post(ctx, work) }()
	select {
	case frame := <-done:
		// The answer ends the try for callbacks too: none is taken any more, and
		// an open one is broken off.
		endCallbacks()
		return out.last(frame)
	case err := <-received:
		return err
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}

// receive hands the tunnel frames of a stream to conn until the stream ends or
// brings a frame that may not follow the work. It returns nil if the caller
// closed the stream.
func receive(stream cyodapb.CalloutService_CalloutServer, conn *calloutstream.Conn) error {
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		tunnel, ok := f.GetFrame().(*cyodapb.CalloutFrame_Tunnel)
		if !ok || conn == nil {
			return status.Error(codes.InvalidArgument, "a frame that may not follow the callout")
		}
		// It fails only when the callback connection is closed. The loop goes on,
		// to see the stream end.
		_ = conn.Feed(tunnel.Tunnel)
	}
}

// newInnerClient returns the HTTP/2 client end of the callback connection.
func newInnerClient(ctx context.Context, conn net.Conn) (*http.ClientConn, error) {
	var h2 http.Protocols
	h2.SetUnencryptedHTTP2(true)
	tr := &http.Transport{
		Protocols:          &h2,
		DisableCompression: true, // a response is passed on as cyoda wrote it
		DialContext:        func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}
	inner, err := tr.NewClientConn(ctx, "http", "cyoda:80")
	if err != nil {
		return nil, fmt.Errorf("failed to open the callback connection: %w", err)
	}
	return inner, nil
}

var errStreamEnded = errors.New("the callout stream has ended")

// sender serialises everything that is sent on a stream, its end included.
type sender struct {
	mu     sync.Mutex
	stream cyodapb.CalloutService_CalloutServer
	ended  bool
}

func (s *sender) send(f *cyodapb.CalloutFrame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return errStreamEnded
	}
	return s.stream.Send(f)
}

// last sends f, after which nothing can be sent.
func (s *sender) last(f *cyodapb.CalloutFrame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	return s.stream.Send(f)
}

// end lets nothing more be sent. The stream's handler must not return while a
// send is under way or can still begin.
func (s *sender) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
}

// Streams holds the callback connection of every callout that carries a pass
// and that the application works on, by its pass.
type Streams struct {
	mu   sync.Mutex
	open map[string]*http.ClientConn
}

// NewStreams returns a Streams without entries.
func NewStreams() *Streams { return &Streams{open: map[string]*http.ClientConn{}} }

// add enters the callback connection of the callout with pass. The returned
// function takes it out again.
func (s *Streams) add(pass string, inner *http.ClientConn) (remove func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open[pass] = inner
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.open[pass] == inner {
			delete(s.open, pass)
		}
	}
}

// find returns the callback connection of the open callout with pass. The
// callout may end at any time; a request on the connection then fails.
func (s *Streams) find(pass string) (*http.ClientConn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inner, ok := s.open[pass]
	return inner, ok
}
