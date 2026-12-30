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
	// keepIdle is how long a connection without a stream is kept. It is shorter
	// than the time after which routers on the way commonly forget a connection
	// and drop what is sent on it without a word.
	keepIdle = time.Minute
	// writeStall is how long the other end may take none of the bytes waiting to
	// be written before its connection is given up.
	writeStall = 15 * time.Second
)

var errClientClosed = errors.New("the endpoint client is closed")

// connections holds the HTTP/2 connections to the endpoints. A stream goes on a
// kept connection that has room for it, or on one of its own; a connection is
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
	streams int
	// shared: other streams may use it. Not before the server has answered the
	// first one, because its limit of streams is unknown until then.
	shared bool
	// retired: no further stream may use it, and it closes after its last one.
	retired bool
}

func newConnections() *connections {
	var h2 http.Protocols
	h2.SetHTTP2(true)
	h2.SetUnencryptedHTTP2(true)
	// The standard dialer has TCP probe an idle connection.
	dialer := &net.Dialer{KeepAlive: -1}
	return &connections{
		open: map[string][]*connection{},
		transport: &http.Transport{
			Protocols:   &h2,
			DialContext: dialer.DialContext,
			TLSClientConfig: &tls.Config{VerifyConnection: func(s tls.ConnectionState) error {
				if s.NegotiatedProtocol != "h2" {
					return errors.New("the server does not offer HTTP/2")
				}
				return nil
			}},
			DisableCompression: true,
			IdleConnTimeout:    keepIdle,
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
	cc, err := cs.transport.NewClientConn(ctx, u.Scheme, net.JoinHostPort(u.Hostname(), u.Port()))
	if err != nil {
		return nil, false, fmt.Errorf("failed to connect: %w", err)
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		_ = cc.Close()
		return nil, false, errClientClosed
	}
	conn = &connection{ClientConn: cc, url: key, streams: 1}
	cs.open[key] = append(cs.open[key], conn)
	return conn, false, nil
}

func (cs *connections) takeKept(key string) (*connection, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed {
		return nil, errClientClosed
	}
	cs.open[key] = slices.DeleteFunc(cs.open[key], func(c *connection) bool { return c.streams == 0 && c.Err() != nil })
	for _, c := range cs.open[key] {
		if c.shared && !c.retired && c.Reserve() == nil {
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
