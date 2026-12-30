package grpc

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/test/bufconn"
)

// bridgeBuffer is how many bytes the in-memory connection to the gRPC server
// holds in each direction.
const bridgeBuffer = 1 << 20

// IsGRPC reports whether r is a gRPC request.
func IsGRPC(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.Header.Get("Content-Type"), "application/grpc")
	// What follows names the encoding of the messages. "application/grpc-web" is
	// another protocol.
	return ok && r.ProtoMajor == 2 && (rest == "" || rest[0] == '+' || rest[0] == ';')
}

// GRPCOverHTTP returns a handler that forwards gRPC requests to s over an
// in-memory connection. s serves them as it serves those of its own port: with
// its interceptors, and a graceful stop waits for the ones in progress. (The
// ServeHTTP of s has no graceful stop.) A request that s does not take is
// answered Unavailable.
//
// The HTTP server's read and write timeouts do not apply to the forwarded
// requests.
//
// Every service must be registered on s before the call. close ends the bridge
// and leaves s as it is. It does not wait for a request in progress and does not
// end it: to drain them, stop s first.
func GRPCOverHTTP(s *googlegrpc.Server) (h http.Handler, close func()) {
	listener := bufconn.Listen(bridgeBuffer)
	var serving sync.WaitGroup
	serving.Go(func() {
		// Serve ends when s stops or the listener closes. A request that comes
		// later gets the failure to connect.
		_ = s.Serve(listener)
	})

	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	transport := &http.Transport{
		Protocols:          &h2c,
		DisableCompression: true, // it would add a header of its own to the request
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		},
	}
	// The proxy sends on each part of a streamed answer as it comes. FlushInterval
	// stays unset: with it the proxy would do the same to an answer without a
	// body, whose header carries the status, and a header sent before the
	// answer's end is known loses it.
	bridge := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "http", "grpc"
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				slog.Warn("gRPC request was not forwarded", "pkg", "grpc", "rpc", rpcName(r.URL.Path), "err", err)
			}
			writeGRPCStatus(w, codes.Unavailable, "the gRPC server did not answer")
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := errors.Join(rc.SetReadDeadline(time.Time{}), rc.SetWriteDeadline(time.Time{})); err != nil {
			slog.Error("failed to lift the time limits of a gRPC request", "pkg", "grpc", "err", err)
			writeGRPCStatus(w, codes.Internal, "internal error")
			return
		}
		bridge.ServeHTTP(w, r)
	})
	return h, func() {
		_ = listener.Close() // never fails
		serving.Wait()
		transport.CloseIdleConnections()
	}
}
