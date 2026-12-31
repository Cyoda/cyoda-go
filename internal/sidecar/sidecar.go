package sidecar

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

const (
	// drainLimit bounds the time from the end of a sidecar's work to the return
	// of Run. Open callouts and callbacks have it to finish.
	drainLimit = 10 * time.Second
	// handshakeTimeout bounds the start of HTTP/2 on a new connection to the
	// callout port, whose other end speaks first and at once. Stopping that
	// server waits for such a connection, and after it up to 5 s for a peer that
	// does not acknowledge the stop. Both must fit in drainLimit.
	handshakeTimeout = 2 * time.Second
	// maxCalloutHeader bounds the metadata of a callout, which is read before the
	// caller is checked. It is two tokens and what proxies on the way add.
	maxCalloutHeader = 64 << 10
	// maxCallbackHeader is what a cyoda node takes on a callout's stream.
	maxCallbackHeader = internalgrpc.MaxHeader
)

var errApplicationGone = errors.New("the application no longer accepts connections")

// Sidecar gives the callouts of a cyoda node to an application and passes the
// application's callbacks on.
type Sidecar struct {
	config    Config
	app       *Application
	callouts  *Callouts
	callbacks http.Handler
	// inClear are the settings with a URL to which requests go without TLS.
	inClear []string
	// keysInClear: the keys that verify callers come without TLS.
	keysInClear bool
	// streamInClear: cyoda calls this compute node without TLS.
	streamInClear bool
}

// New returns a sidecar for cfg. An error names the setting at fault.
func New(cfg Config) (*Sidecar, error) {
	a, err := cfg.parse()
	if err != nil {
		return nil, err
	}
	check := AnyCaller
	if cfg.CallerCheck == CallerCheckToken {
		keys := auth.NewRemoteKeySource(a.cyoda.JoinPath(".well-known", "jwks.json").String(), &http.Client{ // the key source limits the time
			Transport: newRESTConns(),
			// Only cyoda says which keys are its own.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		})
		check = TokenCheck(keys, cfg.Audience, cfg.TenantID)
	}
	streams := NewStreams()
	options := CallbackOptions{Streams: streams, CyodaURL: a.cyoda, GRPCURL: a.grpc}
	if cfg.ClientID != "" {
		token := NewClientToken(a.cyoda, string(cfg.TenantID), cfg.ClientID, cfg.ClientSecret)
		options.Bearer, options.Forget = token.Bearer, token.Forget
	}
	return &Sidecar{
		config:    cfg,
		app:       a.app,
		callouts:  NewCallouts(a.app, streams, check),
		callbacks: NewCallbacks(options),

		inClear:       requestsInClear(cfg, a),
		keysInClear:   cfg.CallerCheck == CallerCheckToken && endpoint.SendsInClear(a.cyoda),
		streamInClear: a.audience != nil && endpoint.SendsInClear(a.audience),
	}, nil
}

// Listen opens the ports for callouts and callbacks. The one for callbacks is on
// loopback whatever the configuration says.
func (s *Sidecar) Listen() (callouts, callbacks net.Listener, err error) {
	if s.config.BindAddress == "" {
		return nil, nil, fmt.Errorf("%s: required, but not set", envBindAddress)
	}
	callouts, err = net.Listen("tcp", net.JoinHostPort(s.config.BindAddress, strconv.Itoa(s.config.Port)))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open the callout port (%s, %s): %w", envBindAddress, envPort, err)
	}
	callbacks, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(s.config.CallbackPort)))
	if err != nil {
		_ = callouts.Close()
		return nil, nil, fmt.Errorf("failed to open the callback port (%s): %w", envCallbackPort, err)
	}
	return callouts, callbacks, nil
}

// Run serves callouts and callbacks until ctx ends or the application is gone,
// and closes both listeners. Callouts wait until the application accepts
// connections; callbacks do not, as it may need cyoda to start.
//
// At the end no new callout is taken, and the open ones have drainLimit to
// finish. Run then returns nil if ctx ended, and an error if the application is
// gone or a server failed. It logs the error it returns.
//
// Run is called once. It refuses a callback listener that is not on loopback,
// because whoever reaches it acts as this compute node.
func (s *Sidecar) Run(ctx context.Context, callouts, callbacks net.Listener) error {
	defer callouts.Close()
	defer callbacks.Close()
	if !onLoopback(callbacks) {
		err := errors.New("the callback listener is not on loopback")
		slog.Error("sidecar not started", "pkg", "sidecar", "err", err)
		return err
	}
	if s.config.CallerCheck == CallerCheckNone && !onLoopback(callouts) {
		slog.Warn("callouts are taken from every caller on a listener that is not on loopback: whoever reaches it can give the application work and gets everything the application sends in its callbacks, access tokens included",
			"pkg", "sidecar", "addr", callouts.Addr().String(), "setting", envCallerCheck)
	}
	if s.streamInClear {
		slog.Warn("cyoda calls this compute node without TLS: everything on the stream travels in clear, access tokens included; use https",
			"pkg", "sidecar", "setting", envAudience)
	}
	if s.keysInClear {
		slog.Warn("the keys that verify callers are read from cyoda without TLS: whoever is on the way there can put in keys of their own and give the application work; use https",
			"pkg", "sidecar", "setting", envCyodaURL)
	}
	if len(s.inClear) > 0 {
		included := "access tokens included"
		if s.config.ClientID != "" && slices.Contains(s.inClear, envCyodaURL) {
			included = "access tokens and the client's secret included"
		}
		slog.Warn("cyoda is reached without TLS: everything sent to cyoda there travels in clear, "+included+"; use https",
			"pkg", "sidecar", "settings", s.inClear)
	}
	slog.Info("sidecar starting", "pkg", "sidecar",
		"callouts", callouts.Addr().String(), "callbacks", callbacks.Addr().String(),
		"callerCheck", s.config.CallerCheck, "application", s.app.server())

	running, end := context.WithCancelCause(ctx)
	defer end(nil)

	callbackServer := newCallbackServer(s.callbacks)
	go func() {
		// After Shutdown it returns too, when running has ended.
		end(fmt.Errorf("the callback server failed: %w", callbackServer.Serve(callbacks)))
	}()
	calloutServer := newCalloutServer(s.callouts)
	if s.app.awaitListening(running) == nil {
		slog.Info("the application accepts connections; callouts are taken", "pkg", "sidecar")
		go func() {
			if err := calloutServer.Serve(callouts); err != nil {
				end(fmt.Errorf("the callout server failed: %w", err))
			}
		}()
		select {
		case <-running.Done():
		case <-s.app.Refused():
			end(errApplicationGone)
		}
	}

	// The first cause stays, so what happens from here on does not change it.
	cause := context.Cause(running)
	stopped := errors.Is(cause, context.Cause(ctx))
	if stopped {
		slog.Info("sidecar stopping", "pkg", "sidecar")
	} else {
		slog.Error("sidecar stopping", "pkg", "sidecar", "err", cause)
	}
	s.drain(calloutServer, callbackServer)
	if stopped {
		return nil
	}
	return cause
}

// drain stops both servers within drainLimit. Callbacks are taken until the last
// callout has ended.
func (s *Sidecar) drain(callouts *grpc.Server, callbacks *http.Server) {
	limit, cancel := context.WithTimeout(context.Background(), drainLimit)
	defer cancel()
	// GracefulStop alone would go on taking streams: a connection takes them until
	// its other end has heard of the stop, and hears of it only when no new
	// connection is still in its handshake.
	s.callouts.Drain()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		callouts.GracefulStop()
	}()
	select {
	case <-finished:
	case <-limit.Done():
		slog.Warn("connections to the callout port are still open and are cut off", "pkg", "sidecar", "after", drainLimit)
		callouts.Stop()
	}
	if callbacks.Shutdown(limit) != nil {
		_ = callbacks.Close()
	}
}

// newCalloutServer returns the gRPC server for callouts, to be served by its own
// transport.
func newCalloutServer(callouts *Callouts) *grpc.Server {
	s := grpc.NewServer(
		grpc.MaxRecvMsgSize(calloutstream.MaxMessage),
		grpc.MaxHeaderListSize(maxCalloutHeader),
		grpc.ConnectionTimeout(handshakeTimeout),
		// A caller that is gone without a word is found by a ping, and its callout
		// ends. A proxy on the way may ping often; grpc's default is to close the
		// connection of one that does.
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 20 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
	)
	cyodapb.RegisterCalloutServiceServer(s, callouts)
	return s
}

// newCallbackServer returns the HTTP server for callbacks. It has no read and no
// write timeout: they would cut off a callback that cyoda still works on, and
// only cyoda and the application know how long one may take.
func newCallbackServer(h http.Handler) *http.Server {
	s := &http.Server{
		Handler:        h,
		Protocols:      new(http.Protocols),
		MaxHeaderBytes: maxCallbackHeader,
		// OPTIONS * is for cyoda to answer, like any other request.
		DisableGeneralOptionsHandler: true,
	}
	s.Protocols.SetHTTP1(true)
	s.Protocols.SetUnencryptedHTTP2(true)
	return s
}

// requestsInClear returns the settings whose URL makes what is sent to cyoda
// cross a network unencrypted.
func requestsInClear(cfg Config, a addresses) []string {
	var settings []string
	if endpoint.SendsInClear(a.cyoda) {
		settings = append(settings, envCyodaURL)
	}
	if cfg.CyodaGRPCURL != "" && endpoint.SendsInClear(a.grpc) {
		settings = append(settings, envCyodaGRPCURL)
	}
	return settings
}

func onLoopback(l net.Listener) bool {
	addr, ok := l.Addr().(*net.TCPAddr)
	return ok && addr.IP.IsLoopback()
}
