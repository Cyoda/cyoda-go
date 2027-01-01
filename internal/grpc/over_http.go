package grpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/contract"
)

const (
	// bridgeBuffer is how many bytes the in-memory connection of one request
	// holds in each direction.
	bridgeBuffer = 32 << 10
	// answerWindow is how many bytes of an answer the bridge takes from the gRPC
	// server before the client has read them.
	answerWindow = 64 << 10

	// lastWrite is how long a request that Finish does not wait for any more can
	// still write to its client, such as the status that says why it ended.
	lastWrite = 500 * time.Millisecond
	// maxOpenCall is how many bytes a call that needs no token may send.
	maxOpenCall = 4 << 10

	serverStopped = "the gRPC server has stopped"
)

// IsGRPC reports whether r is a gRPC request.
func IsGRPC(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.Header.Get("Content-Type"), "application/grpc")
	// What follows names the encoding of the messages. "application/grpc-web" is
	// another protocol.
	return ok && r.ProtoMajor == 2 && (rest == "" || rest[0] == '+' || rest[0] == ';')
}

// GRPCOverHTTP returns a handler that forwards gRPC requests to s, each over an
// in-memory connection of its own that ends with it: whatever a client does to
// the connection reaches only its own call. s serves the requests as it serves
// those of its own port: with its interceptors, and a graceful stop waits for
// the ones in progress. (With the ServeHTTP of s a graceful stop ends them.)
//
// Each request is authenticated by authSvc before it is forwarded, and refused as
// the interceptors of s refuse it. They would do so later: the gRPC server reads
// the whole message of a unary call first, and a client need not send it.
//
// The HTTP server's read and write timeouts do not apply to an authenticated
// request. The one method that needs no token, the health Check, keeps the write
// timeout, and its message has common.UnverifiedTime to arrive.
//
// Every service must be registered on s before the call. close ends the bridge
// and leaves s as it is: new requests are answered Unavailable, and those in
// progress run on, for a stop of s to drain or end. Close the bridge before s is
// stopped. A stop that finds it open is logged at ERROR when a request meets it.
// After the stop, Finish ends what is left of the requests.
func GRPCOverHTTP(s *googlegrpc.Server, authSvc contract.AuthenticationService) (h *GRPCBridge, close func()) {
	b := &GRPCBridge{
		authSvc:  authSvc,
		listener: &bridgeListener{Listener: bufconn.Listen(bridgeBuffer)},
		open:     make(map[*bridgeRequest]struct{}),
	}
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	b.transport = &http.Transport{
		Protocols:          &h2c,
		HTTP2:              &http.HTTP2Config{MaxReceiveBufferPerStream: answerWindow},
		DisableCompression: true, // it would add a header of its own to the request
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := b.listener.DialContext(ctx)
			if err != nil {
				return nil, err
			}
			return newBridgeConn(conn), nil
		},
	}
	b.proxyLog = slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)

	var serving sync.WaitGroup
	serving.Go(func() {
		// Serve ends when s stops or the listener closes. A request that comes
		// later gets the failure to connect.
		_ = s.Serve(b.listener)
	})
	return b, func() {
		b.closing.Store(true)
		_ = b.listener.Close() // never fails
		serving.Wait()
	}
}

// GRPCBridge is the handler of GRPCOverHTTP.
type GRPCBridge struct {
	authSvc   contract.AuthenticationService
	listener  *bridgeListener
	transport *http.Transport
	proxyLog  *log.Logger
	closing   atomic.Bool // by its owner, so that no stop is a failure
	logGone   sync.Once

	mu   sync.Mutex
	open map[*bridgeRequest]struct{} // the requests in progress
}

// bridgeRequest is a request in progress. Its fields do not change.
type bridgeRequest struct {
	client *http.ResponseController // not to be used once the request has left GRPCBridge.open
	ended  chan struct{}
}

// begin enters a request among those in progress, until end is called.
func (b *GRPCBridge) begin(client *http.ResponseController) (end func()) {
	r := &bridgeRequest{client: client, ended: make(chan struct{})}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open[r] = struct{}{}
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.open, r)
		close(r.ended)
	}
}

// Finish waits for the requests in progress to end. Call it after close and a
// stop of the gRPC server: what remains then are answers, or their ends, that
// clients have yet to read. When ctx ends, a request still in progress gets
// lastWrite more to write to its client and is then reset. Without that, a
// client that does not read would hold it for as long as it stays connected.
func (b *GRPCBridge) Finish(ctx context.Context) {
	open := func() []*bridgeRequest {
		b.mu.Lock()
		defer b.mu.Unlock()
		return slices.Collect(maps.Keys(b.open))
	}()
	for _, r := range open {
		select {
		case <-r.ended:
		case <-ctx.Done():
			b.cutOff()
			return
		}
	}
}

// cutOff limits the time in which the requests in progress can write.
func (b *GRPCBridge) cutOff() {
	b.mu.Lock()
	defer b.mu.Unlock()
	until := time.Now().Add(lastWrite) // realtime: a limit on a write to the network
	for r := range b.open {
		// It fails only on a handler without limits, never on net/http's.
		_ = r.client.SetWriteDeadline(until)
	}
}

// bridgeListener knows that it is closed. The gRPC server closes it when it
// stops, before it ends the connections it serves. One it has just accepted it
// may close a moment earlier.
type bridgeListener struct {
	*bufconn.Listener
	closed atomic.Bool
}

func (l *bridgeListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

// bridgeConn is a client end that lets go of its buffers when it is closed:
// net/http keeps a client connection reachable for five seconds after its end.
type bridgeConn struct{ conn atomic.Pointer[net.Conn] }

// closedConn stands in for a bridgeConn's connection once it is closed.
var closedConn = func() net.Conn {
	c, _ := net.Pipe()
	_ = c.Close()
	return c
}()

func newBridgeConn(conn net.Conn) *bridgeConn {
	c := &bridgeConn{}
	c.conn.Store(&conn)
	return c
}

func (c *bridgeConn) Close() error { return (*c.conn.Swap(&closedConn)).Close() }

func (c *bridgeConn) Read(p []byte) (int, error)         { return (*c.conn.Load()).Read(p) }
func (c *bridgeConn) Write(p []byte) (int, error)        { return (*c.conn.Load()).Write(p) }
func (c *bridgeConn) LocalAddr() net.Addr                { return (*c.conn.Load()).LocalAddr() }
func (c *bridgeConn) RemoteAddr() net.Addr               { return (*c.conn.Load()).RemoteAddr() }
func (c *bridgeConn) SetDeadline(t time.Time) error      { return (*c.conn.Load()).SetDeadline(t) }
func (c *bridgeConn) SetReadDeadline(t time.Time) error  { return (*c.conn.Load()).SetReadDeadline(t) }
func (c *bridgeConn) SetWriteDeadline(t time.Time) error { return (*c.conn.Load()).SetWriteDeadline(t) }

// MaxHeader is the most bytes of header a request can have where gRPC comes over
// HTTP/2 to net/http. A connection carries many requests at a time, a few bytes
// on the wire can stand for a large header, and it is held before the caller is
// known.
const MaxHeader = 64 << 10

// ServeHTTP serves the requests of any client. For one that is not known the
// bridge holds nothing while the message or the answer is on its way.
func (b *GRPCBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isUnauthenticatedMethod(r.URL.Path) {
		if r = receiveOpenCall(w, r); r == nil {
			return
		}
	}
	b.ServeCallback(w, r)
}

// receiveOpenCall reads the whole of a call that needs no token and returns the
// request with it. If that is not to be had it answers the call and returns nil.
func receiveOpenCall(w http.ResponseWriter, r *http.Request) *http.Request {
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(common.UnverifiedTime)); err != nil { // realtime: I/O deadline
		refuseWithoutLimits(w, r, err)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxOpenCall+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		writeGRPCStatus(w, codes.DeadlineExceeded, "the message did not arrive in time")
		return nil
	case err != nil:
		writeGRPCStatus(w, codes.Canceled, "the call was cancelled")
		return nil
	case len(body) > maxOpenCall:
		writeGRPCStatus(w, codes.ResourceExhausted, "the message is too large")
		return nil
	}
	r = r.WithContext(r.Context()) // a copy
	r.Body = io.NopCloser(bytes.NewReader(body))
	return r
}

// refuseWithoutLimits answers a request whose time limits cannot be set.
func refuseWithoutLimits(w http.ResponseWriter, r *http.Request, err error) {
	writeInternal(withRequestEvent(r.Context(), rpcName(r.URL.Path), "", ""), w,
		common.Internal("failed to set the time limits of a gRPC request", err))
}

// ServeCallback serves the requests of a compute node that has shown the pass of
// a callout. It is ServeHTTP without the limits of a call that needs no token.
func (b *GRPCBridge) ServeCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeGRPCStatus(w, codes.InvalidArgument, "a gRPC request is a POST")
		return
	}
	rc := http.NewResponseController(w)
	if !isUnauthenticatedMethod(r.URL.Path) {
		if err := b.authenticate(r); err != nil {
			slog.Warn("gRPC auth failed", "pkg", "grpc", "method", common.ShortenPath(r.URL.Path), "err", err)
			writeGRPCStatus(w, codes.Unauthenticated, "authentication failed")
			return
		}
		if err := errors.Join(rc.SetReadDeadline(time.Time{}), rc.SetWriteDeadline(time.Time{})); err != nil {
			refuseWithoutLimits(w, r, err)
			return
		}
		common.MarkVerified(r.Context())
	}
	defer b.begin(rc)()
	deadline, limited := clientDeadline(r)
	notForwarded := func(w http.ResponseWriter, r *http.Request, err error) {
		expired := limited && !time.Now().Before(deadline) // realtime: the client's own time limit
		b.notForwarded(w, r, expired, err)
	}

	// Not transport.RoundTrip: its connections are shared between requests.
	conn, err := b.transport.NewClientConn(r.Context(), "http", "grpc:80")
	if err != nil {
		notForwarded(w, r, err)
		return
	}
	defer conn.Close()
	var gRPC http.RoundTripper = conn
	if isUnauthenticatedMethod(r.URL.Path) {
		gRPC = wholeAnswer{conn}
	}
	// The proxy sends on each part of a streamed answer as it comes. FlushInterval
	// stays unset: with it the proxy would do the same to an answer without a
	// body, whose header carries the status, and a header sent before the
	// answer's end is known loses it.
	proxy := &httputil.ReverseProxy{
		Transport: gRPC,
		Rewrite: func(r *httputil.ProxyRequest) {
			// A host that is invalid, or trailers, which gRPC requests do not
			// have, would fail the call. Nothing behind the bridge reads them.
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "grpc", ""
			r.Out.Trailer = nil
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Body = &bridgeAnswer{ReadCloser: resp.Body, answer: resp, listener: b.listener}
			return nil
		},
		ErrorHandler: notForwarded,
		ErrorLog:     b.proxyLog,
	}
	proxy.ServeHTTP(w, r)
}

// wholeAnswer takes the whole of a small answer from the gRPC server and closes
// the connection, so that a client which does not read the answer holds none.
type wholeAnswer struct{ conn *http.ClientConn }

func (t wholeAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	defer t.conn.Close()
	resp, err := t.conn.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	return resp, nil
}

// authenticate checks the token as the interceptors do, who check it again and
// give the call its principal.
func (b *GRPCBridge) authenticate(r *http.Request) error {
	md := metadata.MD{"authorization": r.Header.Values("Authorization")}
	_, err := authenticateFromMetadata(metadata.NewIncomingContext(r.Context(), md), b.authSvc)
	return err
}

// bridgeAnswer is the body of an answer. One that the server's stop breaks off
// ends with the status Unavailable, as the client of a lost connection sees it.
type bridgeAnswer struct {
	io.ReadCloser
	answer   *http.Response
	listener *bridgeListener
}

func (a *bridgeAnswer) Read(p []byte) (int, error) {
	n, err := a.ReadCloser.Read(p)
	if err != nil && err != io.EOF && a.listener.closed.Load() {
		a.answer.Trailer = http.Header{
			"Grpc-Status":  {strconv.Itoa(int(codes.Unavailable))},
			"Grpc-Message": {url.PathEscape(serverStopped)},
		}
		err = io.EOF
	}
	return n, err
}

// notForwarded answers a request that got no answer from the gRPC server. An
// answer that breaks off later for another reason than the server's stop is
// reset by the proxy, which logs it at DEBUG.
//
// Only a stop of the server that the bridge's owner did not announce is a
// failure of this node, and the listener tells it: the server also closes a
// connection because of what the client sent. It is logged once, because how
// many requests meet a stopped server is up to the clients.
func (b *GRPCBridge) notForwarded(w http.ResponseWriter, r *http.Request, expired bool, err error) {
	attrs := []any{"pkg", "grpc", "rpc", rpcName(r.URL.Path), "err", err}
	switch {
	case expired:
		writeGRPCStatus(w, codes.DeadlineExceeded, "the call's deadline has passed")
	case r.Context().Err() != nil:
		writeGRPCStatus(w, codes.Canceled, "the call was cancelled")
	case b.listener.closed.Load():
		if !b.closing.Load() {
			b.logGone.Do(func() { slog.Error("failed to forward a gRPC request: the gRPC server has stopped", attrs...) })
		}
		writeGRPCStatus(w, codes.Unavailable, serverStopped)
	default:
		slog.Debug("gRPC request was not completed", attrs...)
		writeGRPCStatus(w, codes.Unavailable, "the call was not completed")
	}
}

// clientDeadline is the end of the time limit the client set for the call. The
// gRPC server applies the limit: it resets a call that has passed it, and the
// reset does not say why. Read before the call is forwarded, this deadline is
// never later than the server's.
func clientDeadline(r *http.Request) (time.Time, bool) {
	limit := r.Header.Get("Grpc-Timeout")
	if limit == "" {
		return time.Time{}, false
	}
	units := map[byte]string{'H': "h", 'M': "m", 'S': "s", 'm': "ms", 'u': "us", 'n': "ns"}
	last := len(limit) - 1
	d, err := time.ParseDuration(limit[:last] + units[limit[last]])
	if err != nil {
		// The server refuses a malformed limit. One too long to express never
		// passes.
		return time.Time{}, false
	}
	return time.Now().Add(d), true // realtime: the client's own time limit
}
