package calloutstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
)

// frames is what both ends of the stream have in common.
type frames interface {
	Send(*cyodapb.CalloutFrame) error
	Recv() (*cyodapb.CalloutFrame, error)
}

func newConn(s frames) *Conn {
	return New(func(p []byte) error {
		return s.Send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}})
	})
}

// receive hands the stream's tunnel frames to c until the stream ends.
func receive(s frames, c *Conn) {
	defer c.Close()
	for {
		f, err := s.Recv()
		if err != nil {
			return
		}
		if err := c.Feed(f.GetTunnel()); err != nil {
			return
		}
	}
}

// computeNode serves the callout stream and hands out its end of the
// connection inside.
type computeNode struct {
	cyodapb.UnimplementedCalloutServiceServer
	conns chan *Conn
}

func (n *computeNode) Callout(s cyodapb.CalloutService_CalloutServer) error {
	c := newConn(s)
	n.conns <- c
	receive(s, c)
	return nil
}

// oneConnListener accepts one connection, then waits to be closed.
type oneConnListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error   { close(l.done); return nil }
func (l *oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }

func unencryptedHTTP2() *http.Protocols {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &p
}

// openTunnel opens a callout stream over loopback, serves h on Cyoda's end of
// the connection inside it and returns the compute node's end.
func openTunnel(t *testing.T, h http.Handler) *Conn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	node := &computeNode{conns: make(chan *Conn, 1)}
	gs := grpc.NewServer()
	cyodapb.RegisterCalloutServiceServer(gs, node)
	go gs.Serve(lis)
	t.Cleanup(gs.Stop)

	cc, err := grpc.NewClient("passthrough:///"+lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	stream, err := cyodapb.NewCalloutServiceClient(cc).Callout(t.Context())
	if err != nil {
		t.Fatalf("open the stream: %v", err)
	}
	served := newConn(stream)
	t.Cleanup(func() { served.Close() })
	go receive(stream, served)

	inner := &oneConnListener{conns: make(chan net.Conn, 1), done: make(chan struct{})}
	inner.conns <- served
	srv := &http.Server{Handler: h, Protocols: unencryptedHTTP2()}
	go srv.Serve(inner)
	t.Cleanup(func() { srv.Close() })

	select {
	case c := <-node.conns:
		t.Cleanup(func() { c.Close() })
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not reach the compute node")
		return nil
	}
}

// httpClient makes the one HTTP/2 client connection over c. The client reads
// at most window bytes of a response ahead of its caller; 0 is the default.
func httpClient(t *testing.T, c net.Conn, window int) *http.ClientConn {
	t.Helper()
	tr := &http.Transport{
		Protocols:   unencryptedHTTP2(),
		HTTP2:       &http.HTTP2Config{MaxReceiveBufferPerStream: window},
		DialContext: func(context.Context, string, string) (net.Conn, error) { return c, nil },
	}
	cc, err := tr.NewClientConn(t.Context(), "http", "cyoda:80")
	if err != nil {
		t.Fatalf("client connection: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func request(t *testing.T, ctx context.Context, method, path string, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, method, "http://cyoda"+path, body)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return r
}

func TestConn_SlowReaderDoesNotHoldUpAnother(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 1<<20)
	bigWritten := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/big", func(w http.ResponseWriter, _ *http.Request) {
		w.Write(big)
		close(bigWritten)
	})
	mux.HandleFunc("/small", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "small") })
	// A window far below 1 MiB keeps the rest of the big response unread on
	// the server.
	hc := httpClient(t, openTunnel(t, mux), 64<<10)

	slow, err := hc.RoundTrip(request(t, t.Context(), "GET", "/big", nil))
	if err != nil {
		t.Fatalf("big request: %v", err)
	}
	defer slow.Body.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fast, err := hc.RoundTrip(request(t, ctx, "GET", "/small", nil))
	if err != nil {
		t.Fatalf("second request beside an unread response: %v", err)
	}
	defer fast.Body.Close()
	if got, err := io.ReadAll(fast.Body); err != nil || string(got) != "small" {
		t.Fatalf("second response = %q, %v", got, err)
	}
	select {
	case <-bigWritten:
		t.Fatal("the big response was written in full, so nothing was held back")
	default:
	}

	if got, err := io.ReadAll(slow.Body); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("big response: %d bytes, equal=%v, err=%v", len(got), bytes.Equal(got, big), err)
	}
}

func TestConn_TenMiBBothWays(t *testing.T) {
	body := make([]byte, 10<<20)
	rand.Read(body)
	hc := httpClient(t, openTunnel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	})), 0)

	resp, err := hc.RoundTrip(request(t, t.Context(), "POST", "/echo", bytes.NewReader(body)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the response: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("the response differs from the request: %d bytes, want %d", len(got), len(body))
	}
}

func TestConn_CancelReachesTheHandler(t *testing.T) {
	started, cancelled := make(chan struct{}), make(chan struct{})
	hc := httpClient(t, openTunnel(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})), 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failed := make(chan error, 1)
	req := request(t, ctx, "GET", "/", nil)
	go func() {
		_, err := hc.RoundTrip(req)
		failed <- err
	}()
	await(t, started, "the request did not reach the handler")
	cancel()
	await(t, cancelled, "the cancellation did not reach the handler")
	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request returned %v", err)
	}
}

func await(t *testing.T, c <-chan struct{}, failure string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatal(failure)
	}
}

func TestConn_GRPCThroughIt(t *testing.T) {
	inner := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(inner, health.NewServer())
	t.Cleanup(inner.Stop)
	c := openTunnel(t, inner)

	cc, err := grpc.NewClient("passthrough:///cyoda",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return c, nil }))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	hc := grpc_health_v1.NewHealthClient(cc)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	resp, err := hc.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if resp.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("status = %v, want SERVING", resp.GetStatus())
	}
	_, err = hc.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: "unknown"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("unknown service: %v, want NotFound", err)
	}
}

func TestConn_WriteSendsSmallFrames(t *testing.T) {
	var sizes []int
	var sent [][]byte // the frames themselves: send may keep them
	c := New(func(p []byte) error {
		sizes = append(sizes, len(p))
		sent = append(sent, p)
		return nil
	})
	defer c.Close()
	data := make([]byte, 2*maxFrame+1)
	rand.Read(data)

	if n, err := c.Write(data); n != len(data) || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if len(sizes) != 3 || sizes[0] != 32<<10 || sizes[1] != 32<<10 || sizes[2] != 1 {
		t.Fatalf("frame sizes = %v", sizes)
	}
	if !bytes.Equal(bytes.Join(sent, nil), data) {
		t.Fatal("the frames do not hold the written bytes")
	}
}

func TestConn_SendErrorFailsTheConnection(t *testing.T) {
	lost := errors.New("stream lost")
	sends := 0
	c := New(func([]byte) error {
		sends++
		if sends == 2 {
			return lost
		}
		return nil
	})
	defer c.Close()

	if n, err := c.Write(make([]byte, 2*maxFrame)); n != maxFrame || !errors.Is(err, lost) || !errors.Is(err, ErrSend) {
		t.Fatalf("Write = %d, %v; want one frame written, the send error and ErrSend", n, err)
	}
	if _, err := c.Write([]byte("x")); !errors.Is(err, lost) || !errors.Is(err, ErrSend) || sends != 2 {
		t.Fatalf("Write after a failed one = %v after %d sends", err, sends)
	}
}

func TestConn_FeedWaitsForTheReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(nil)
		defer c.Close()
		data := make([]byte, 1<<20+1)
		rand.Read(data)
		for _, half := range [][]byte{data[:1<<19], data[1<<19 : 1<<20]} {
			if err := c.Feed(half); err != nil {
				t.Fatalf("Feed up to 1 MiB: %v", err)
			}
		}
		fed := make(chan error, 1)
		go func() { fed <- c.Feed(data[1<<20:]) }()
		synctest.Wait()
		select {
		case err := <-fed:
			t.Fatalf("Feed with 1 MiB unread returned %v", err)
		default:
		}

		got := make([]byte, len(data))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("read: %v", err)
		}
		if err := <-fed; err != nil {
			t.Fatalf("Feed after the read: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Fatal("the bytes read differ from the bytes fed")
		}
	})
}

func TestConn_HoldsLittleMoreThanTheUnreadBytes(t *testing.T) {
	c := New(nil)
	defer c.Close()
	data := make([]byte, 1<<20)
	rand.Read(data)
	piece := make([]byte, 1000)

	before := heapInUse()
	if err := c.Feed(data); err != nil {
		t.Fatalf("Feed: %v", err)
	}
	// Three times the buffer, in small pieces, with 1 MiB unread throughout.
	for range 3 * len(data) / len(piece) {
		if n, err := c.Read(piece); n != len(piece) || err != nil {
			t.Fatalf("Read = %d, %v", n, err)
		}
		if err := c.Feed(piece); err != nil {
			t.Fatalf("Feed: %v", err)
		}
	}
	held := int64(heapInUse()) - int64(before)
	runtime.KeepAlive(data)
	if limit := int64(len(data) + 128<<10); held > limit {
		t.Fatalf("%d bytes held for 1 MiB unread, want at most %d", held, limit)
	}
}

func heapInUse() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestConn_ZeroLengthReadDoesNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(nil)
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(time.Second)) // ends a read that blocks
		if n, err := c.Read(nil); n != 0 || err != nil {
			t.Fatalf("Read = %d, %v; want 0, nil", n, err)
		}
	})
}

func TestConn_CloseUnblocksReadWriteFeed(t *testing.T) {
	for name, block := range map[string]func(*Conn) error{
		"Read":  func(c *Conn) error { _, err := c.Read(make([]byte, 1)); return err },
		"Write": func(c *Conn) error { _, err := c.Write([]byte("x")); return err },
		"Feed":  func(c *Conn) error { return c.Feed(make([]byte, 1<<20+1)) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				streamEnd := make(chan struct{})
				defer close(streamEnd)
				c := New(func([]byte) error { <-streamEnd; return nil })
				returned := make(chan error, 1)
				go func() { returned <- block(c) }()
				synctest.Wait()
				select {
				case err := <-returned:
					t.Fatalf("returned %v before Close", err)
				default:
				}

				if err := c.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				synctest.Wait()
				select {
				case err := <-returned:
					if !errors.Is(err, net.ErrClosed) {
						t.Fatalf("returned %v, want net.ErrClosed", err)
					}
				default:
					t.Fatal("still blocked after Close")
				}
				if err := block(c); !errors.Is(err, net.ErrClosed) {
					t.Fatalf("after Close: %v, want net.ErrClosed", err)
				}
			})
		})
	}
}

func TestConn_Deadlines(t *testing.T) {
	read := func(c *Conn) error { _, err := c.Read(make([]byte, 1)); return err }
	write := func(c *Conn) error { _, err := c.Write([]byte("x")); return err }

	// blocked runs f on a connection whose sends block, with set called while
	// f waits, and returns f's error and how long it waited.
	blocked := func(t *testing.T, f func(*Conn) error, set func(*Conn)) (error, time.Duration) {
		streamEnd := make(chan struct{})
		defer close(streamEnd)
		c := New(func([]byte) error { <-streamEnd; return nil })
		defer c.Close()
		start := time.Now()
		returned := make(chan error, 1)
		go func() { returned <- f(c) }()
		synctest.Wait()
		set(c)
		return <-returned, time.Since(start)
	}

	for name, tc := range map[string]struct {
		call func(*Conn) error
		set  func(*Conn)
		want time.Duration
	}{
		"read":        {read, func(c *Conn) { c.SetReadDeadline(time.Now().Add(time.Second)) }, time.Second},
		"write":       {write, func(c *Conn) { c.SetWriteDeadline(time.Now().Add(time.Second)) }, time.Second},
		"both, read":  {read, func(c *Conn) { c.SetDeadline(time.Now().Add(time.Second)) }, time.Second},
		"both, write": {write, func(c *Conn) { c.SetDeadline(time.Now().Add(time.Second)) }, time.Second},
		"in the past": {read, func(c *Conn) { c.SetReadDeadline(time.Unix(1, 0)) }, 0},
		"moved": {read, func(c *Conn) {
			c.SetReadDeadline(time.Now().Add(time.Second))
			c.SetReadDeadline(time.Now().Add(time.Minute))
		}, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				err, waited := blocked(t, tc.call, tc.set)
				var ne net.Error
				if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
					t.Fatalf("error = %v, want a deadline error", err)
				}
				if waited != tc.want {
					t.Fatalf("waited %v, want %v", waited, tc.want)
				}
			})
		})
	}

	t.Run("a read goes on after its deadline is lifted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := New(nil)
			defer c.Close()
			c.SetReadDeadline(time.Now())
			if err := read(c); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("read past its deadline: %v", err)
			}
			c.SetReadDeadline(time.Time{})
			if err := c.Feed([]byte("x")); err != nil {
				t.Fatalf("Feed: %v", err)
			}
			if err := read(c); err != nil {
				t.Fatalf("read without a deadline: %v", err)
			}
		})
	})

	t.Run("a write refused past its deadline does not end writing", func(t *testing.T) {
		var sent strings.Builder
		c := New(func(p []byte) error { sent.Write(p); return nil })
		defer c.Close()
		c.SetWriteDeadline(time.Unix(1, 0))
		if err := write(c); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("write past its deadline: %v", err)
		}
		c.SetWriteDeadline(time.Time{})
		if err := write(c); err != nil {
			t.Fatalf("write without a deadline: %v", err)
		}
		if sent.String() != "x" {
			t.Fatalf("sent %q, want only the second write", sent.String())
		}
	})

	// The frame of a write that timed out may still be sent, so nothing can
	// follow it.
	t.Run("a write that timed out ends writing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			streamEnd := make(chan struct{})
			var sent strings.Builder
			c := New(func(p []byte) error { <-streamEnd; sent.Write(p); return nil })
			defer c.Close()
			c.SetWriteDeadline(time.Now().Add(time.Second))
			p := []byte("x")
			if _, err := c.Write(p); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("write: %v", err)
			}
			p[0] = 'z' // the caller's again
			c.SetWriteDeadline(time.Time{})
			if _, err := c.Write([]byte("y")); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("write after one that timed out: %v", err)
			}
			close(streamEnd)
			synctest.Wait()
			if sent.String() != "x" {
				t.Fatalf("sent %q, want only the first frame", sent.String())
			}
		})
	})

	t.Run("after Close", func(t *testing.T) {
		c := New(nil)
		c.Close()
		if err := c.SetDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetDeadline = %v, want net.ErrClosed", err)
		}
	})
}
