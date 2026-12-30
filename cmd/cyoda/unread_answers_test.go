package main

import (
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/proto"

	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/app"
)

// The frames of HTTP/2 that the tests use, and their flags.
const (
	frameData, frameHeaders, frameReset, frameSettings, framePing, frameWindow = 0, 1, 3, 4, 6, 8

	flagAck, flagEndStream, flagEndHeaders = 1, 1, 4
)

// unreadingClient is an HTTP/2 connection. Its answers have a window of the bytes
// it was made with until openWindow is called. Once started with read it answers
// pings.
type unreadingClient struct {
	t      *testing.T
	conn   net.Conn
	frames chan frame
	next   uint32
}

type frame struct {
	kind, flags byte
	stream      uint32
	payload     []byte
}

func newUnreadingClient(t *testing.T, addr string, window uint32) *unreadingClient {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := &unreadingClient{t: t, conn: conn, frames: make(chan frame, 1000), next: 1}
	if _, err := io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	const initialWindowSize = 4
	_ = c.write(frameSettings, 0, 0, binary.BigEndian.AppendUint32([]byte{0, initialWindowSize}, window))
	return c
}

func (c *unreadingClient) write(kind, flags byte, stream uint32, payload []byte) error {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(payload))<<8|uint32(kind))
	b = binary.BigEndian.AppendUint32(append(b, flags), stream)
	_, err := c.conn.Write(append(b, payload...))
	return err
}

func (c *unreadingClient) read() {
	defer close(c.frames)
	for {
		var h [9]byte
		if _, err := io.ReadFull(c.conn, h[:]); err != nil {
			return
		}
		payload := make([]byte, binary.BigEndian.Uint32(h[:])>>8)
		if _, err := io.ReadFull(c.conn, payload); err != nil {
			return
		}
		f := frame{h[3], h[4], binary.BigEndian.Uint32(h[5:]), payload}
		if f.kind == framePing && f.flags&flagAck == 0 {
			_ = c.write(framePing, flagAck, 0, payload)
		}
		c.frames <- f
	}
}

// request sends a request, with a body unless that is nil. The value of each
// field is sent repeat times, for a few bytes each time after the first.
func (c *unreadingClient) request(body []byte, repeat int, fields ...string) (stream uint32) {
	stream = c.next
	c.next += 2
	var block []byte
	for i := 0; i < len(fields); i += 2 {
		block = append(block, 0x40) // a literal that enters the table
		for _, s := range fields[i : i+2] {
			block = appendHPACKString(block, s)
		}
		if !strings.HasPrefix(fields[i], ":") {
			for range repeat - 1 {
				block = append(block, 0x80|62) // the newest entry of the table
			}
		}
	}
	flags := byte(flagEndHeaders)
	if body == nil {
		flags |= flagEndStream
	}
	_ = c.write(frameHeaders, flags, stream, block)
	if body != nil {
		_ = c.write(frameData, flagEndStream, stream, body)
	}
	return stream
}

func appendHPACKString(b []byte, s string) []byte {
	if len(s) < 127 {
		return append(append(b, byte(len(s))), s...)
	}
	return append(binary.AppendUvarint(append(b, 127), uint64(len(s)-127)), s...)
}

// openWindow lets the answer of stream come.
func (c *unreadingClient) openWindow(stream uint32) {
	_ = c.write(frameWindow, 0, stream, []byte{0, 1, 0, 0})
}

// ended returns when each stream ended and how: reset, or with its answer.
func (c *unreadingClient) ended(streams []uint32, within time.Duration) map[uint32]string {
	ends := map[uint32]string{}
	timeout := time.After(within)
	for len(ends) < len(streams) {
		select {
		case f, ok := <-c.frames:
			switch {
			case !ok:
				c.t.Error("the server closed the connection")
				return ends
			case !slices.Contains(streams, f.stream):
			case f.kind == frameReset:
				ends[f.stream] = "reset"
			case f.kind <= frameHeaders && f.flags&flagEndStream != 0:
				ends[f.stream] = "answered"
			}
		case <-timeout:
			return ends
		}
	}
	return ends
}

func grpcFields(method string) []string {
	return []string{":method", "POST", ":scheme", "http", ":path", method, ":authority", "x", "content-type", "application/grpc"}
}

func getFields(path string, more ...string) []string {
	return append([]string{":method", "GET", ":scheme", "http", ":path", path, ":authority", "x"}, more...)
}

// A client that does not let its answers come would hold each request, and what
// it brought, for as long as it stays connected. The server does not know the
// client, so it does not wait.
func TestHTTPServer_EndsUnreadAnswersToUnverifiedCallers(t *testing.T) {
	t.Parallel() // it takes the seconds an answer has
	addr, _ := startServers(t, serveGRPC, withJWT(t))
	c := newUnreadingClient(t, addr, 0)
	go c.read()
	empty := make([]byte, 5) // an empty gRPC message
	cookie := strings.Repeat("a", 3900)
	streams := map[uint32]string{
		c.request(empty, 1, grpcFields(grpc_health_v1.Health_Check_FullMethodName)...):             "health Check",
		c.request(empty, 1, grpcFields(cyodapb.CloudEventsService_EntityManage_FullMethodName)...): "refused gRPC call",
		c.request(nil, 15, getFields("/entity/x", "cookie", cookie)...):                            "refused REST request",
		c.request(nil, 1, getFields("/health")...):                                                 "health route",
		c.request(nil, 1, getFields("/help")...):                                                   "help",
		c.request(nil, 1, getFields("/openapi.json")...):                                           "OpenAPI document",
		c.request(nil, 1, getFields("/.well-known/jwks.json")...):                                  "keys",
		c.request(nil, 1, getFields("/tenants/a/oauth/token")...):                                  "token endpoint",
		c.request(nil, 30, getFields("/health", "cookie", cookie)...):                              "header too long",
	}
	var ids []uint32
	for id := range streams {
		ids = append(ids, id)
	}
	ends := c.ended(ids, time.Minute)
	for id, name := range streams {
		if ends[id] == "" {
			t.Errorf("%s: open after a minute", name)
		}
	}
}

// Nothing checks the token of a request for a public document, so a valid one
// makes no difference.
func TestHTTPServer_EndsUnreadPublicDocumentsWithAToken(t *testing.T) {
	t.Parallel()
	addr, _ := startServers(t, serveGRPC) // mock IAM: every token is valid
	c := newUnreadingClient(t, addr, 0)
	go c.read()
	id := c.request(nil, 1, getFields("/help", "authorization", "Bearer x")...)
	if end := c.ended([]uint32{id}, time.Minute)[id]; end != "reset" {
		t.Errorf("the unread document: %q, want reset", end)
	}
}

// A verified client reads as slowly as it likes.
func TestHTTPServer_KeepsUnreadAnswersToVerifiedCallers(t *testing.T) {
	t.Parallel()
	addr, _ := startServers(t, serveGRPC) // mock IAM: every caller is verified
	create, err := proto.Marshal(orderRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	c := newUnreadingClient(t, addr, 0)
	go c.read()
	ids := []uint32{
		c.request(nil, 1, getFields("/entity/x")...),
		c.request(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(create))), create...), 1, grpcFields(cyodapb.CloudEventsService_EntityManage_FullMethodName)...),
	}
	if ends := c.ended(ids, 8*time.Second); len(ends) != 0 {
		t.Errorf("ended while unread: %v", ends)
	}
	for _, id := range ids {
		c.openWindow(id)
	}
	ends := c.ended(ids, time.Minute)
	for _, id := range ids {
		if ends[id] != "answered" {
			t.Errorf("stream %d: %q once it is read, want answered", id, ends[id])
		}
	}
}

// A client that takes nothing from its socket cannot even be told that a request
// is reset. It is not idle, because it goes on sending.
func TestAPIServer_ClosesAConnectionThatIsNotRead(t *testing.T) {
	t.Parallel()
	cfg := app.DefaultConfig()
	cfg.HTTP.ServeGRPC = true
	cfg.GRPC.KeepAliveInterval, cfg.GRPC.KeepAliveTimeout = 1, 1
	c := newUnreadingClient(t, serveOn(t, newAPIServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, 64<<20)) // more than the sockets hold
	}), cfg)), 1<<30)
	_ = c.write(frameWindow, 0, 0, binary.BigEndian.AppendUint32(nil, 1<<30))
	c.request(nil, 1, getFields("/")...)
	start := time.Now()
	for time.Since(start) < time.Minute {
		if err := c.write(framePing, 0, 0, make([]byte, 8)); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the connection is open after a minute")
}

// HTTP/1.1 clients see nothing of the rule, whatever they ask for.
func TestHTTPServer_SlowHandlerOverHTTP1(t *testing.T) {
	t.Parallel()
	cfg := app.DefaultConfig()
	cfg.HTTP.ServeGRPC = true
	addr := serveOn(t, newAPIServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(6 * time.Second)
		_, _ = io.WriteString(w, "late")
	}), cfg))
	resp, err := http.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "late" {
		t.Errorf("answered %q, %v", body, err)
	}
}
