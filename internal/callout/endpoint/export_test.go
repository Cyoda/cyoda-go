package endpoint

import (
	"context"
	"maps"
	"net"
	"slices"
	"time"
	"unsafe"

	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// Ended is closed once the end of s has arrived.
func Ended(s internalgrpc.EndpointStream) <-chan struct{} { return s.(*stream).ended }

// UseMetadataServer makes c ask the server at url for Google ID tokens.
func (c *Client) UseMetadataServer(url string) { c.google = newGoogleLogin(url) }

// WallClockSetBack makes d pass since every Google ID token of c was asked for,
// while the wall clock was set back by as much. Package time offers no way to
// move one clock reading only; the seconds of the wall clock's are at bit 30 of
// the first word.
func (c *Client) WallClockSetBack(d time.Duration) {
	c.google.mu.Lock()
	defer c.google.mu.Unlock()
	for audience, token := range c.google.tokens {
		token.asked = token.asked.Add(-d)
		*(*uint64)(unsafe.Pointer(&token.asked)) += uint64(d/time.Second) << 30
		c.google.tokens[audience] = token
	}
}

// LastHeard makes every connection of c one on which the other end was last
// heard d ago.
func (c *Client) LastHeard(d time.Duration) {
	c.conns.mu.Lock()
	defer c.conns.mu.Unlock()
	for _, conns := range c.conns.open {
		for _, conn := range conns {
			func() {
				conn.heard.mu.Lock()
				defer conn.heard.mu.Unlock()
				conn.heard.at = time.Now().Add(-d)
			}()
		}
	}
}

// UseDialer makes every connection of c one that dial returns.
func (c *Client) UseDialer(dial func(context.Context) (net.Conn, error)) {
	c.conns.transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := dial(ctx)
		if err != nil {
			return nil, err
		}
		return heardConn{conn, ctx.Value(heardKey{}).(*heard)}, nil
	}
}

// Connections is the number of connections c holds.
func (c *Client) Connections() int {
	c.conns.mu.Lock()
	defer c.conns.mu.Unlock()
	n := 0
	for _, conns := range c.conns.open {
		n += len(conns)
	}
	return n
}

// Expiries returns the number of connections that c holds now whose idle time is
// still running when it is called.
func (c *Client) Expiries() func() int {
	c.conns.mu.Lock()
	defer c.conns.mu.Unlock()
	held := slices.Concat(slices.Collect(maps.Values(c.conns.open))...)
	return func() int {
		c.conns.mu.Lock()
		defer c.conns.mu.Unlock()
		n := 0
		for _, conn := range held {
			if conn.expiry != nil && conn.expiry.Stop() {
				n++
			}
		}
		return n
	}
}

// IdleTime is how long a connection without a stream is kept.
const IdleTime = connFresh
