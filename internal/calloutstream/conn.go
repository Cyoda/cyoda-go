// Package calloutstream carries a network connection inside a callout stream.
package calloutstream

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

// What both ends of a callout stream must agree on beside the frames.
const (
	// MaxMessage is the most bytes one message of the stream may have. Both
	// ends set it as their gRPC receive limit.
	MaxMessage = 16 << 20
	// TokenKey is the metadata key of the callout token.
	TokenKey = "cyoda-callout-token"
)

const (
	maxFrame  = 32 << 10 // the most bytes one frame carries
	maxUnread = 1 << 20  // the most received bytes held for Read
	blockSize = 32 << 10 // the piece in which memory for them is taken and freed
)

// ErrSend marks the failure of a Write whose frame could not be sent. The
// stream is gone or broken, and nothing more can be written.
var ErrSend = errors.New("failed to send a frame")

// Conn is one end of a connection whose bytes travel as frames of a stream.
// Write sends frames; the stream's receive loop passes the ones that arrive to
// Feed, and Read returns their bytes. The bytes in between are buffered, so that a
// write does not wait for the other end's read: two ends that both write first
// and read later would wait for each other for ever.
//
// The stream belongs to the caller, who closes the Conn when the stream ends.
// Close does not end the stream.
type Conn struct {
	send func(p []byte) error

	writing sync.Mutex // held for a whole Write; taken before mu

	mu      sync.Mutex
	changed sync.Cond // on mu; signalled at every change of the fields below
	closed  bool
	// The unread bytes, oldest first. Every block but the last is filled to its
	// capacity, and a block goes when it is filled and read, so the memory held
	// is less than two blocks above the unread bytes.
	blocks        [][]byte
	unread        int   // bytes in blocks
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

// New returns a connection that sends each frame with send, which may keep p.
//
// The connection makes one call of send at a time. The caller serialises send
// with the stream's other senders and with CloseSend. Close and a write
// deadline do not wait for a call of send: it may still be running after them,
// or even begin just after Close has returned. It must return when the stream
// ends.
//
// Close must be called from outside the loop that calls Feed: a loop blocked in
// Feed does not see the stream end, and only Close or a Read ends its wait.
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
		for !c.closed && c.unread == maxUnread {
			c.changed.Wait()
		}
		if c.closed {
			return net.ErrClosed
		}
		last := len(c.blocks) - 1
		if last < 0 || len(c.blocks[last]) == cap(c.blocks[last]) {
			c.blocks = append(c.blocks, make([]byte, 0, blockSize))
			last++
		}
		b := c.blocks[last]
		n := min(len(p), cap(b)-len(b), maxUnread-c.unread)
		c.blocks[last] = append(b, p[:n]...)
		c.unread += n
		p = p[n:]
		c.changed.Broadcast()
	}
	return nil
}

func (c *Conn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for !c.closed && !c.readDeadline.passed && c.unread == 0 {
		c.changed.Wait()
	}
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.readDeadline.passed {
		return 0, os.ErrDeadlineExceeded
	}
	n := 0
	for n < len(p) && c.unread > 0 {
		m := copy(p[n:], c.blocks[0])
		n += m
		c.unread -= m
		c.blocks[0] = c.blocks[0][m:]
		if cap(c.blocks[0]) == 0 {
			c.blocks[0] = nil
			c.blocks = c.blocks[1:]
		}
	}
	c.changed.Broadcast()
	return n, nil
}

// Write returns when all of p is sent. When a send fails, or the deadline passes
// while a frame is being sent, every further Write fails: whether that frame was
// sent is not known, so nothing can follow it. A deadline that passes between
// frames does not end writing: Write works again once the deadline is moved.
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

	// send cannot be interrupted, so it runs on its own. It gets a copy: the
	// caller of Write may use p again as soon as Write returns, and a gRPC
	// message must not change after it is sent.
	frame := bytes.Clone(p)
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
		c.writeErr = fmt.Errorf("%w: %w", ErrSend, sendErr)
	case c.closed:
		return net.ErrClosed
	default:
		c.writeErr = os.ErrDeadlineExceeded
	}
	return c.writeErr
}

// Close makes every pending and later Read, Write and Feed return
// net.ErrClosed, except one of no bytes, which does nothing and succeeds.
// Bytes not yet read are dropped.
func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.blocks, c.unread = nil, 0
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
