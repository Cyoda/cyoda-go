package endpoint

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"
)

const (
	// connFresh is how long a connection is trusted after the other end was last
	// heard on it. Routers on the way forget a connection on which nothing
	// happens and drop what is sent on it without a word, and a node that was
	// frozen meanwhile does not know. A new stream on such a connection would
	// wait for ready in vain. An idle connection closes after the same time, as
	// it is of no more use.
	connFresh = 10 * time.Second
	// writeStall is how long the other end may take none of the bytes waiting to
	// be written before its connection is given up.
	writeStall = 15 * time.Second
)

var errClientClosed = errors.New("the endpoint client is closed")

// connections holds the HTTP/2 connections to the endpoints. A stream goes on a
// kept connection that has room for it and is known to work, or on one of its own; a connection is
// made only by a stream that needs it.
type connections struct {
	transport *http.Transport

	mu     sync.Mutex
	closed bool
	open   map[string][]*connection // by the endpoint's URL
}

// connection is guarded by connections.mu.
type connection struct {
	*http.ClientConn
	url     string
	heard   *heard
	streams int
	// shared: other streams may use it. Not before the server has answered the
	// first one, because its limit of streams is unknown until then.
	shared bool
	// retired: no further stream may use it, and it closes after its last one.
	retired bool
}

// heard is when the other end was last heard on a connection.
type heard struct {
	mu sync.Mutex
	at time.Time
}

func (h *heard) now() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.at = time.Now() // realtime: age of a connection
}

// lately reports whether that was less than connFresh ago, by the monotonic or
// the wall clock, whichever says more. The monotonic clock can stand still while
// the host or container is suspended, and the wall clock can be set back.
func (h *heard) lately() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now() // realtime: age of a connection
	return max(now.Sub(h.at), now.Round(0).Sub(h.at.Round(0))) < connFresh
}

// heardConn notes in heard when something is received.
type heardConn struct {
	net.Conn
	heard *heard
}

func (c heardConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.heard.now()
	}
	return n, err
}

// heardKey is the context key under which take gives the dialer the heard of
// the new connection.
type heardKey struct{}

func newConnections() *connections {
	var h2 http.Protocols
	h2.SetHTTP2(true)
	h2.SetUnencryptedHTTP2(true)
	// The standard dialer has TCP probe an idle connection.
	dialer := &net.Dialer{KeepAlive: -1}
	return &connections{
		open: map[string][]*connection{},
		transport: &http.Transport{
			Protocols: &h2,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dialer.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return heardConn{c, ctx.Value(heardKey{}).(*heard)}, nil
			},
			TLSClientConfig: &tls.Config{VerifyConnection: func(s tls.ConnectionState) error {
				if s.NegotiatedProtocol != "h2" {
					return errors.New("the server does not offer HTTP/2")
				}
				return nil
			}},
			DisableCompression: true,
			IdleConnTimeout:    connFresh,
			HTTP2:              &http.HTTP2Config{WriteByteTimeout: writeStall},
		},
	}
}

// take returns a connection to u with room for one more stream, and whether it
// was in use before. The caller makes one RoundTrip on it, then calls release.
func (cs *connections) take(ctx context.Context, u *url.URL) (conn *connection, kept bool, err error) {
	key := u.String()
	conn, err = cs.takeKept(key)
	if conn != nil || err != nil {
		return conn, true, err
	}
	h := &heard{}
	cc, err := cs.transport.NewClientConn(context.WithValue(ctx, heardKey{}, h), u.Scheme, net.JoinHostPort(u.Hostname(), u.Port()))
	if err != nil {
		return nil, false, fmt.Errorf("failed to connect: %w", err)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		_ = cc.Close()
		return nil, false, errClientClosed
	}
	conn = &connection{ClientConn: cc, url: key, heard: h, streams: 1}
	cs.open[key] = append(cs.open[key], conn)
	return conn, false, nil
}

func (cs *connections) takeKept(key string) (*connection, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		return nil, errClientClosed
	}
	cs.open[key] = slices.DeleteFunc(cs.open[key], func(c *connection) bool {
		useless := c.streams == 0 && (c.Err() != nil || !c.heard.lately())
		if useless {
			_ = c.Close()
		}
		return useless
	})
	for _, c := range cs.open[key] {
		if c.shared && !c.retired && c.heard.lately() && c.Reserve() == nil {
			c.streams++
			return c, nil
		}
	}
	return nil, nil
}

// share lets other streams use c. The server has answered on it, and the first
// thing a server sends is its settings.
func (cs *connections) share(c *connection) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	c.shared = true
}

// retire lets no further stream use c.
func (cs *connections) retire(c *connection) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	c.retired = true
}

// release gives a stream's place on c back.
func (cs *connections) release(c *connection) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	c.streams--
	if c.streams == 0 && (c.retired || !c.shared) {
		cs.open[c.url] = slices.DeleteFunc(cs.open[c.url], func(o *connection) bool { return o == c })
		_ = c.Close()
	}
}

// close closes every connection, those with streams included.
func (cs *connections) close() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.closed = true
	for _, conns := range cs.open {
		for _, c := range conns {
			_ = c.Close()
		}
	}
	clear(cs.open)
}
