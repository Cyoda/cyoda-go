// Package calloutstream carries a network connection inside a callout stream.
package calloutstream

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

const (
	maxFrame  = 32 << 10 // the most bytes one frame carries
	maxUnread = 1 << 20  // the most received bytes held for Read
)

// Conn is one end of a connection whose bytes travel as frames of a stream.
// Write sends frames; the stream's receive loop passes the ones that arrive to
// Feed, and Read returns their bytes. The bytes in between are buffered: both
// ends of an HTTP/2 connection begin with a write, and would wait for each
// other for ever if a write had to wait for the other end's read.
//
// The stream belongs to the caller, who closes the Conn when the stream ends.
// Close does not end the stream.
type Conn struct {
	send func(p []byte) error

	writing sync.Mutex // held for a whole Write; taken before mu
	frame   []byte     // the frame being sent; guarded by writing

	mu            sync.Mutex
	changed       sync.Cond // on mu; signalled at every change of the fields below
	closed        bool
	unread        bytes.Buffer
	writeErr      error // the failure that ended writing
	readDeadline  deadline
	writeDeadline deadline
}

var _ net.Conn = (*Conn)(nil)

// deadline is guarded by Conn.mu.
type deadline struct {
	timer  *time.Timer
	passed bool
}

// New returns a connection that sends each frame with send. The connection
// calls send from one goroutine at a time; send must not keep p after it
// returns. A send still running when Close or a write deadline ends the Write
// is left to finish, which it must do when the stream ends.
func New(send func(p []byte) error) *Conn {
	c := &Conn{send: send}
	c.changed.L = &c.mu
	return c
}

// Feed adds received bytes for Read. While 1 MiB is unread it blocks, until
// Read makes room or the connection is closed.
func (c *Conn) Feed(p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(p) > 0 {
		for !c.closed && c.unread.Len() >= maxUnread {
			c.changed.Wait()
		}
		if c.closed {
			return net.ErrClosed
		}
		n := min(len(p), maxUnread-c.unread.Len())
		c.unread.Write(p[:n])
		p = p[n:]
		c.changed.Broadcast()
	}
	return nil
}

func (c *Conn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for !c.closed && !c.readDeadline.passed && c.unread.Len() == 0 {
		c.changed.Wait()
	}
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.readDeadline.passed {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := c.unread.Read(p)
	c.changed.Broadcast()
	return n, err
}

// Write returns when all of p is sent. After a failed send or a write that
// timed out, every further Write fails: whether the last frame was sent is not
// known, so nothing can follow it.
func (c *Conn) Write(p []byte) (int, error) {
	c.writing.Lock()
	defer c.writing.Unlock()
	written := 0
	for written < len(p) {
		end := min(written+maxFrame, len(p))
		if err := c.sendFrame(p[written:end]); err != nil {
			return written, err
		}
		written = end
	}
	return written, nil
}

// sendFrame sends one frame and waits for it. The caller holds writing.
func (c *Conn) sendFrame(p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	if c.writeErr != nil {
		return c.writeErr
	}
	if c.writeDeadline.passed {
		return os.ErrDeadlineExceeded
	}

	// send cannot be interrupted, so it runs on its own and works on a copy:
	// the caller of Write may use p again as soon as Write returns. A send that
	// is left behind keeps the copy, and no other frame follows it.
	c.frame = append(c.frame[:0], p...)
	frame := c.frame
	var sent bool
	var sendErr error
	go func() {
		err := c.send(frame)
		c.mu.Lock()
		defer c.mu.Unlock()
		sent, sendErr = true, err
		c.changed.Broadcast()
	}()
	for !sent && !c.closed && !c.writeDeadline.passed {
		c.changed.Wait()
	}
	switch {
	case sent && sendErr == nil:
		return nil
	case sent:
		c.writeErr = fmt.Errorf("failed to send a frame: %w", sendErr)
	case c.closed:
		return net.ErrClosed
	default:
		c.writeErr = os.ErrDeadlineExceeded
	}
	return c.writeErr
}

// Close makes every pending and later Read, Write and Feed return
// net.ErrClosed. Bytes not yet read are dropped.
func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.unread = bytes.Buffer{}
	c.readDeadline.stop()
	c.writeDeadline.stop()
	c.changed.Broadcast()
	return nil
}

func (c *Conn) SetDeadline(t time.Time) error {
	return c.setDeadlines(t, &c.readDeadline, &c.writeDeadline)
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.setDeadlines(t, &c.readDeadline)
}

func (c *Conn) SetWriteDeadline(t time.Time) error {
	return c.setDeadlines(t, &c.writeDeadline)
}

func (c *Conn) setDeadlines(t time.Time, ds ...*deadline) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	for _, d := range ds {
		d.stop()
		d.passed = false
		if t.IsZero() {
			continue
		}
		left := time.Until(t) // realtime: I/O deadline
		if left <= 0 {
			d.passed = true
			continue
		}
		var timer *time.Timer
		timer = time.AfterFunc(left, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			// A timer that fired while the deadline was being replaced has no
			// say any more.
			if d.timer == timer {
				d.passed = true
				c.changed.Broadcast()
			}
		})
		d.timer = timer
	}
	c.changed.Broadcast()
	return nil
}

func (d *deadline) stop() {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

type addr struct{}

func (addr) Network() string { return "callout" }
func (addr) String() string  { return "callout-stream" }

func (c *Conn) LocalAddr() net.Addr  { return addr{} }
func (c *Conn) RemoteAddr() net.Addr { return addr{} }
