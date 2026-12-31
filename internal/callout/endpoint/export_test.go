package endpoint

import (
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
