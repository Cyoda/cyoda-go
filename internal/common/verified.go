package common

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"
)

// UnverifiedTime is how long a caller that is not verified may take to bring a
// small request, and again to take the answer.
const UnverifiedTime = 5 * time.Second

type verifiedKey struct{}

// MarkVerified records that the caller of the request with ctx is known: it has
// brought a valid token, or a transaction token that cyoda signed. Call it before
// the answer is written.
func MarkVerified(ctx context.Context) {
	if v, ok := ctx.Value(verifiedKey{}).(*atomic.Bool); ok {
		v.Store(true)
	}
}

// LimitUnverified is for the handler of a server that takes HTTP/2 from anyone.
// There a client can leave the answers to hundreds of requests on one connection
// unread, and each holds what its request brought. So an answer that the handler
// writes to a request that nothing has called MarkVerified for must be taken
// within UnverifiedTime, counted from its start, or the request is reset. The
// answers to a verified caller, and those over HTTP/1.1, have the server's own
// write timeout and no other.
//
// An answer for which the handler only sets headers, as a gRPC status without a
// message is, does not start that time and does not need it: HTTP/2's flow control
// does not hold headers back. A client that takes nothing at all from its
// connection blocks them too, and that connection the server's WriteByteTimeout
// ends.
//
// The answers that net/http gives by itself, such as 431, reach no handler. For
// them the server gets UnverifiedTime as its write timeout if it has none, and
// the handler here lifts that.
func LimitUnverified(srv *http.Server) {
	next, configured := srv.Handler, srv.WriteTimeout
	if configured == 0 {
		srv.WriteTimeout = UnverifiedTime
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if configured == 0 {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) // never fails on net/http's writer
		}
		if r.ProtoMajor != 2 {
			next.ServeHTTP(w, r)
			return
		}
		limited := &limitedWriter{ResponseWriter: w}
		if configured > 0 {
			limited.end = time.Now().Add(configured) // realtime: a limit on a write to the network
		}
		next.ServeHTTP(limited, r.WithContext(context.WithValue(r.Context(), verifiedKey{}, &limited.verified)))
	})
}

// limitedWriter limits the time for an answer when its first write starts, because
// only then is it settled whether the caller is verified.
type limitedWriter struct {
	http.ResponseWriter
	verified atomic.Bool
	end      time.Time // of the server's write timeout, zero if it has none
	started  bool
}

func (w *limitedWriter) start() {
	if w.started {
		return
	}
	w.started = true
	until := time.Now().Add(UnverifiedTime) // realtime: a limit on a write to the network
	if w.verified.Load() || !w.end.IsZero() && w.end.Before(until) {
		return
	}
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(until) // never fails on net/http's writer
}

func (w *limitedWriter) WriteHeader(status int) {
	w.start()
	w.ResponseWriter.WriteHeader(status)
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	w.start()
	return w.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the writer beneath.
func (w *limitedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
