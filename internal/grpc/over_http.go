package grpc

import (
	"context"
	"errors"
	"fmt"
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

// answerWindow is how many bytes of one answer the bridge takes from the gRPC
// server before the client has read them.
const answerWindow = 64 << 10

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
		Protocols: &h2c,
		// The window of the whole connection stays at its default of 1 GiB: all
		// clients share the connection, and with a small one the answers some
		// leave unread would hold up those of the others.
		HTTP2:              &http.HTTP2Config{MaxReceiveBufferPerStream: answerWindow},
		DisableCompression: true, // it would add a header of its own to the request
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := listener.DialContext(ctx)
			switch {
			case err == nil:
				return bridgeConn{conn}, nil
			case ctx.Err() != nil:
				return nil, err // the client left; the server may be well
			default:
				return nil, serverGone(err)
			}
		},
	}
	// The proxy sends on each part of a streamed answer as it comes. FlushInterval
	// stays unset: with it the proxy would do the same to an answer without a
	// body, whose header carries the status, and a header sent before the
	// answer's end is known loses it.
	bridge := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			// Nothing behind the bridge reads the host, and one the client made
			// up can be invalid.
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "grpc", ""
			// gRPC has no request trailers, and its server ends the connection,
			// with the calls of every other client, when it gets some.
			r.Out.Trailer = nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			deadline, _ := r.Context().Value(clientDeadlineKey{}).(time.Time)
			switch {
			case errors.Is(err, errServerGone):
				slog.Error("failed to reach the gRPC server", "pkg", "grpc", "rpc", rpcName(r.URL.Path), "err", err)
				writeGRPCStatus(w, codes.Unavailable, "the gRPC server did not answer")
			case !deadline.IsZero() && !time.Now().Before(deadline): // realtime: the client's own time limit
				writeGRPCStatus(w, codes.DeadlineExceeded, "the call's deadline has passed")
			case r.Context().Err() != nil:
				writeGRPCStatus(w, codes.Canceled, "the call was cancelled")
			default:
				writeGRPCStatus(w, codes.Unavailable, "the call was not completed")
			}
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeGRPCStatus(w, codes.InvalidArgument, "a gRPC request is a POST")
			return
		}
		rc := http.NewResponseController(w)
		if err := errors.Join(rc.SetReadDeadline(time.Time{}), rc.SetWriteDeadline(time.Time{})); err != nil {
			slog.Error("failed to lift the time limits of a gRPC request", "pkg", "grpc", "err", err)
			writeGRPCStatus(w, codes.Internal, "internal error")
			return
		}
		if deadline, ok := clientDeadline(r); ok {
			r = r.WithContext(context.WithValue(r.Context(), clientDeadlineKey{}, deadline))
		}
		bridge.ServeHTTP(w, r)
	})
	return h, func() {
		_ = listener.Close() // never fails
		serving.Wait()
		transport.CloseIdleConnections()
	}
}

// errServerGone marks the loss of the gRPC server: the bridge cannot connect to
// it, or its connection broke. It is the one failure of the bridge that is this
// server's own and is logged as such. Every other comes from what one client
// sent or stopped sending, and a client must not be able to fill the log.
var errServerGone = errors.New("the gRPC server is gone")

// bridgeConn marks the errors of the connection to the gRPC server with
// errServerGone.
type bridgeConn struct{ net.Conn }

func (c bridgeConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, serverGone(err)
}

func (c bridgeConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, serverGone(err)
}

func serverGone(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", errServerGone, err)
}

type clientDeadlineKey struct{}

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
