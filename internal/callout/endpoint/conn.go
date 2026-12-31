package endpoint

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/cyoda/cyoda-go/internal/common"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

const (
	// connFresh is how long a connection is trusted after the other end was last
	// heard on it. Routers on the way forget a connection on which nothing
	// happens and drop what is sent on it without a word, and a node that was
	// frozen meanwhile does not know. A new stream on such a connection would
	// wait for ready in vain. A connection without a stream is dropped after
	// the same time, as it is of no more use.
	connFresh = 10 * time.Second
	// writeStall is how long the other end may take none of the bytes waiting to
	// be written before its connection is given up.
	writeStall = 15 * time.Second
)

// connections holds the HTTP/2 connections to the endpoints. A stream goes on a
// kept connection that has room for it and is known to work, or on one of its
// own; a connection is made only by a stream that needs it.
type connections struct {
	transport *http.Transport
	// closing ends when the client is closed. It is ended with mu held, so that
	// no connection is added after close has taken them all.
	closing context.Context
	end     context.CancelFunc

	mu   sync.Mutex
	open map[string][]*connection // by the endpoint's URL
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
	// expiry drops the connection after its idle time. It runs while a kept
	// connection has no stream.
	expiry *time.Timer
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

// lately reports whether that was less than connFresh ago.
func (h *heard) lately() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return common.Elapsed(h.at) < connFresh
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
	closing, end := context.WithCancel(context.Background())
	return &connections{
		closing: closing,
		end:     end,
		open:    map[string][]*connection{},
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
	conn = &connection{ClientConn: cc, url: key, heard: h, streams: 1}
	if !cs.add(conn) {
		_ = cc.Close()
		return nil, false, internalgrpc.ErrDialerClosed
	}
	return conn, false, nil
}

// add reports false if the client is closed.
func (cs *connections) add(c *connection) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed() {
		return false
	}
	cs.open[c.url] = append(cs.open[c.url], c)
	return true
}

// takeKept returns nil if no kept connection can take the stream.
func (cs *connections) takeKept(key string) (*connection, error) {
	var useless []*connection
	defer func() { closeAll(useless) }() // after the lock is given back

	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed() {
		return nil, internalgrpc.ErrDialerClosed
	}
	cs.open[key] = slices.DeleteFunc(cs.open[key], func(c *connection) bool {
		if c.streams > 0 || c.Err() == nil && c.heard.lately() {
			return false
		}
		c.expiry.Stop()
		useless = append(useless, c)
		return true
	})
	for _, c := range cs.open[key] {
		if c.shared && !c.retired && c.heard.lately() && c.Reserve() == nil {
			if c.streams == 0 {
				c.expiry.Stop()
			}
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
	if cs.leave(c) {
		_ = c.Close()
	}
}

// leave takes a stream off c and reports whether c is of no more use. If it is,
// it is no longer in open; if not, and this was its last stream, its idle time
// starts.
func (cs *connections) leave(c *connection) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	c.streams--
	if c.streams > 0 {
		return false
	}
	if c.shared && !c.retired && !cs.closed() {
		c.expiry = time.AfterFunc(connFresh, func() { cs.expire(c) })
		return false
	}
	cs.drop(c)
	return true
}

// expire drops and closes c, unless a stream has taken it since its idle time
// ended.
func (cs *connections) expire(c *connection) {
	if cs.dropIdle(c) {
		_ = c.Close()
	}
}

// dropIdle reports whether c had no stream and so was dropped.
func (cs *connections) dropIdle(c *connection) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if c.streams > 0 {
		return false
	}
	cs.drop(c)
	return true
}

// drop takes c out of open. The caller holds mu.
func (cs *connections) drop(c *connection) {
	cs.open[c.url] = slices.DeleteFunc(cs.open[c.url], func(o *connection) bool { return o == c })
}

// closed reports whether close was called.
func (cs *connections) closed() bool { return cs.closing.Err() != nil }

// close closes every connection, those with streams included.
func (cs *connections) close() {
	closeAll(cs.takeAll())
}

// takeAll ends closing and returns the connections that are open.
func (cs *connections) takeAll() []*connection {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.end()
	all := slices.Concat(slices.Collect(maps.Values(cs.open))...)
	for _, c := range all {
		if c.streams == 0 {
			c.expiry.Stop()
		}
	}
	clear(cs.open)
	return all
}

// closeAll closes conns. The caller does not hold connections.mu: closing can
// wait for a peer that takes no bytes.
func closeAll(conns []*connection) {
	for _, c := range conns {
		_ = c.Close()
	}
}
