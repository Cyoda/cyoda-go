package endpoint

import "time"

// UseMetadataServer makes c ask the server at url for Google ID tokens.
func (c *Client) UseMetadataServer(url string) { c.google = newGoogleLogin(url) }

// LastHeard makes every connection of c one on which the other end was last
// heard d ago.
func (c *Client) LastHeard(d time.Duration) {
	c.conns.mu.Lock()
	defer c.conns.mu.Unlock()
	for _, conns := range c.conns.open {
		for _, conn := range conns {
			conn.heard.mu.Lock()
			conn.heard.at = time.Now().Add(-d)
			conn.heard.mu.Unlock()
		}
	}
}
