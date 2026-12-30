package grpc

import (
	"crypto/subtle"
	"log/slog"
	"net"
	"net/http"
	"sync"

	"google.golang.org/grpc/codes"

	"github.com/cyoda/cyoda-go/internal/cluster/proxy"
	"github.com/cyoda/cyoda-go/internal/common"
)

// What one try's connection holds of request bodies that no handler has read
// yet, for one request and for all of them.
const (
	callbackRequestWindow    = 256 << 10
	callbackConnectionWindow = 1 << 20
)

// CallbackDoor serves the callbacks a compute node makes on a callout's own
// stream. They come over an HTTP/2 connection inside the stream, of which the
// compute node is the client, and are answered by the server's public handlers,
// so authentication, the joined transaction, limits and error answers are those
// of the public doors.
type CallbackDoor struct {
	rest, grpc http.Handler
}

// NewCallbackDoor returns a door to rest, the public HTTP handler, and to grpc,
// the public gRPC server as GRPCBridge.ServeCallback gives it.
func NewCallbackDoor(rest, grpc http.Handler) *CallbackDoor {
	return &CallbackDoor{rest: rest, grpc: grpc}
}

// Serve serves the callbacks of one try of a callout on conn. Only a request
// that carries pass, the transaction token of this very try, reaches a handler;
// with an empty pass none does. No time limit applies. Four callbacks that each
// leave 256 KiB of their body unread hold up the bodies of the others.
//
// stop is called when the try ends. It closes conn and ends the contexts of the
// callbacks still running. It does not wait for their handlers: a request that
// has joined the transaction runs to its end, and the callout's end waits for
// it where the transaction is held.
func (d *CallbackDoor) Serve(conn net.Conn, pass string) (stop func()) {
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Each door reads the pass under a name of its own, and what is
			// checked here is what the door will read.
			next, key := d.rest, proxy.TxTokenHeader
			if IsGRPC(r) {
				next, key = d.grpc, proxy.GRPCTxTokenKey
			}
			if !carriesPass(r.Header, key, pass) {
				WriteRefusal(w, r, common.Operational(http.StatusForbidden, common.ErrCodeForbidden,
					"a callback on a callout's stream must carry that callout's transaction token"), codes.PermissionDenied)
				return
			}
			next.ServeHTTP(w, r)
		}),
		Protocols:      &h2c,
		MaxHeaderBytes: MaxHeader, // held before the pass is checked
		HTTP2: &http.HTTP2Config{
			MaxReceiveBufferPerStream:     callbackRequestWindow,
			MaxReceiveBufferPerConnection: callbackConnectionWindow,
		},
		// Broken connections, which are the compute node's doing, and panics.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
		// "OPTIONS *" needs the pass as well: without this net/http answers it.
		DisableGeneralOptionsHandler: true,
	}
	listener := &oneConnListener{conn: make(chan net.Conn, 1), closed: make(chan struct{}), addr: conn.LocalAddr()}
	listener.conn <- conn
	// Serve ends with srv.Close, and says only that.
	go func() { _ = srv.Serve(listener) }()
	return func() {
		_ = conn.Close() // first, so that nothing waits on the connection
		_ = srv.Close()
	}
}

// carriesPass reports whether h has exactly one value under key and it is pass.
// Of several values a reader further in could take another than the one checked.
func carriesPass(h http.Header, key, pass string) bool {
	values := h.Values(key)
	return pass != "" && len(values) == 1 && subtle.ConstantTimeCompare([]byte(values[0]), []byte(pass)) == 1
}

// oneConnListener accepts one connection.
type oneConnListener struct {
	conn   chan net.Conn
	closed chan struct{}
	close  sync.Once
	addr   net.Addr
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error {
	l.close.Do(func() { close(l.closed) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return l.addr }
