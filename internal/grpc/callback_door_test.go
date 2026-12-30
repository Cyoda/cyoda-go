package grpc

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpchealth "google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	"github.com/cyoda/cyoda-go/internal/common/commontest"
)

const thisPass = "pass-of-this-try"

// callbackConn returns the two ends of a callout's inner connection: the
// server's and the compute node's.
func callbackConn(t *testing.T) (pnode, cnode *calloutstream.Conn) {
	pnode = calloutstream.New(func(p []byte) error { return cnode.Feed(p) })
	cnode = calloutstream.New(func(p []byte) error { return pnode.Feed(p) })
	t.Cleanup(func() {
		_ = pnode.Close()
		_ = cnode.Close()
	})
	return pnode, cnode
}

// h2cTransport is an HTTP/2 client on the one connection conn.
func h2cTransport(conn net.Conn) *http.Transport {
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	return &http.Transport{
		Protocols:          &h2c,
		DisableCompression: true,
		DialContext:        func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}
}

func grpcClientOn(t *testing.T, dial func(context.Context, string) (net.Conn, error)) *googlegrpc.ClientConn {
	t.Helper()
	cc, err := googlegrpc.NewClient("passthrough:///callback",
		googlegrpc.WithTransportCredentials(insecure.NewCredentials()),
		googlegrpc.WithContextDialer(dial))
	if err != nil {
		t.Fatalf("failed to create the gRPC client: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// callbackClient serves one inner connection from door and returns a gRPC
// client on it.
func callbackClient(t *testing.T, door *CallbackDoor, pass string) *googlegrpc.ClientConn {
	t.Helper()
	pnode, cnode := callbackConn(t)
	t.Cleanup(door.Serve(pnode, pass))
	return grpcClientOn(t, func(context.Context, string) (net.Conn, error) { return cnode, nil })
}

// callbackHTTP serves one inner connection from door and returns an HTTP
// client on it.
func callbackHTTP(t *testing.T, door *CallbackDoor, pass string) *http.Client {
	t.Helper()
	pnode, cnode := callbackConn(t)
	t.Cleanup(door.Serve(pnode, pass))
	return &http.Client{Transport: h2cTransport(cnode)}
}

func callbackContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// refusedEverywhere makes each kind of callback with the metadata or headers
// that headers gives for the name the pass goes under at that door, and checks
// the refusal.
func refusedEverywhere(t *testing.T, pass string, headers func(key string) []string) {
	t.Helper()
	var ran atomic.Int32
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran.Add(1) })
	door := NewCallbackDoor(handler, handler)
	ctx := callbackContext(t)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://pnode/api/entity/1", nil)
	if err != nil {
		t.Fatalf("failed to build the request: %v", err)
	}
	kv := headers("X-Tx-Token")
	for i := 0; i < len(kv); i += 2 {
		// Not Add: the spelling of the name goes to the transport as it is.
		req.Header[kv[i]] = append(req.Header[kv[i]], kv[i+1])
	}
	resp, err := callbackHTTP(t, door, pass).Do(req)
	if err != nil {
		t.Fatalf("REST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("REST: status %d, want 403", resp.StatusCode)
	} else {
		commontest.ExpectErrorCode(t, resp, "FORBIDDEN")
	}

	client := cyodapb.NewCloudEventsServiceClient(callbackClient(t, door, pass))
	gctx := metadata.AppendToOutgoingContext(ctx, headers("tx-token")...)
	for name, call := range fourRPCs(client) {
		ce, err := call(gctx)
		if err != nil {
			t.Errorf("%s: %v, want the error envelope", name, err)
			continue
		}
		wantRefusalEnvelope(t, name, ce, "FORBIDDEN")
	}
	if _, err := client.EntityModelManage(gctx, &cepb.CloudEvent{}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("entityModelManage: %v, want PermissionDenied", err)
	}
	if n := ran.Load(); n != 0 {
		t.Errorf("a handler ran for %d refused callbacks", n)
	}
}

// fourRPCs calls each entity and search RPC and returns the first message of
// its answer.
func fourRPCs(c cyodapb.CloudEventsServiceClient) map[string]func(context.Context) (*cepb.CloudEvent, error) {
	first := func(s googlegrpc.ServerStreamingClient[cepb.CloudEvent], err error) (*cepb.CloudEvent, error) {
		if err != nil {
			return nil, err
		}
		ce, err := s.Recv()
		if err != nil {
			return nil, err
		}
		if _, err := s.Recv(); err != io.EOF {
			return nil, err
		}
		return ce, nil
	}
	in := &cepb.CloudEvent{Id: "request"}
	return map[string]func(context.Context) (*cepb.CloudEvent, error){
		EntityTransactionResponse + " entityManage": func(ctx context.Context) (*cepb.CloudEvent, error) {
			return c.EntityManage(ctx, in)
		},
		EntityTransactionResponse + " entityManageCollection": func(ctx context.Context) (*cepb.CloudEvent, error) {
			return first(c.EntityManageCollection(ctx, in))
		},
		EntityResponse + " entitySearch": func(ctx context.Context) (*cepb.CloudEvent, error) {
			return c.EntitySearch(ctx, in)
		},
		EntityResponse + " entitySearchCollection": func(ctx context.Context) (*cepb.CloudEvent, error) {
			return first(c.EntitySearchCollection(ctx, in))
		},
	}
}

// wantRefusalEnvelope checks ce against name, which begins with the type of
// the event the RPC answers.
func wantRefusalEnvelope(t *testing.T, name string, ce *cepb.CloudEvent, wantCode string) {
	t.Helper()
	if wantType, _, _ := strings.Cut(name, " "); ce.GetType() != wantType {
		t.Errorf("%s: answered a %q", name, ce.GetType())
	}
	payload := parseResponsePayload(t, ce)
	if payload["success"] != false {
		t.Errorf("%s: success = %v, want false", name, payload["success"])
	}
	fault, _ := payload["error"].(map[string]any)
	message, _ := fault["message"].(string)
	if fault["code"] != "CLIENT_ERROR" || !strings.HasPrefix(message, wantCode+":") {
		t.Errorf("%s: error = %v, want CLIENT_ERROR with a message that begins with %s", name, fault, wantCode)
	}
}

func TestCallbackDoor_PassMustBeThisTrys(t *testing.T) {
	const other = "pass-of-that-try"
	otherDoorsKey := map[string]string{"X-Tx-Token": "tx-token", "tx-token": "X-Tx-Token"}
	for name, headers := range map[string]func(key string) []string{
		"no pass":                      func(string) []string { return nil },
		"another pass":                 func(k string) []string { return []string{k, other} },
		"an empty pass":                func(k string) []string { return []string{k, ""} },
		"the beginning of the pass":    func(k string) []string { return []string{k, thisPass[:4]} },
		"more than the pass":           func(k string) []string { return []string{k, thisPass + "x"} },
		"the pass in another case":     func(k string) []string { return []string{k, strings.ToUpper(thisPass)} },
		"two passes, this one first":   func(k string) []string { return []string{k, thisPass, k, other} },
		"two passes, this one last":    func(k string) []string { return []string{k, other, k, thisPass} },
		"this pass twice":              func(k string) []string { return []string{k, thisPass, k, thisPass} },
		"two spellings of the name":    func(k string) []string { return []string{k, thisPass, strings.ToUpper(k), other} },
		"two passes in one value":      func(k string) []string { return []string{k, thisPass + ", " + other} },
		"the other door's name":        func(k string) []string { return []string{otherDoorsKey[k], thisPass} },
		"another pass here, not there": func(k string) []string { return []string{k, other, otherDoorsKey[k], thisPass} },
		"a binary key":                 func(k string) []string { return []string{k + "-bin", thisPass} },
	} {
		t.Run(name, func(t *testing.T) { refusedEverywhere(t, thisPass, headers) })
	}
}

// A callout without a transaction has no pass, and nothing equals it.
func TestCallbackDoor_NoPassNoCallbacks(t *testing.T) {
	for name, headers := range map[string]func(key string) []string{
		"no pass":       func(string) []string { return nil },
		"an empty pass": func(k string) []string { return []string{k, ""} },
	} {
		t.Run(name, func(t *testing.T) { refusedEverywhere(t, "", headers) })
	}
}

// net/http answers "OPTIONS *" itself unless it is told not to.
func TestCallbackDoor_ServerWideOptionsNeedsThePass(t *testing.T) {
	client := callbackHTTP(t, NewCallbackDoor(http.NotFoundHandler(), http.NotFoundHandler()), thisPass)
	req := (&http.Request{
		Method: http.MethodOptions,
		URL:    &url.URL{Scheme: "http", Host: "pnode", Opaque: "*"},
		Header: http.Header{},
	}).WithContext(callbackContext(t))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("OPTIONS *: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("OPTIONS * without a pass: status %d, want 403", resp.StatusCode)
	}
}

// A proxy drops the headers that "Connection" names, so on the way to the gRPC
// server it could drop the pass that was checked: the call would then run
// outside the transaction. HTTP/2 has no such header and the request is refused.
func TestCallbackDoor_ConnectionHeaderCannotDropThePass(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the callback reached a handler") })
	client := cyodapb.NewCloudEventsServiceClient(callbackClient(t, NewCallbackDoor(h, h), thisPass))
	ctx := metadata.AppendToOutgoingContext(callbackContext(t), "tx-token", thisPass, "connection", "tx-token")
	if ce, err := client.EntityManage(ctx, &cepb.CloudEvent{}); err == nil {
		t.Errorf("answered %v, want a refusal", ce)
	}
}

func TestCallbackDoor_REST(t *testing.T) {
	rest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Seen", r.Method+" "+r.URL.String()+" "+r.Header.Get("X-Tx-Token")+" "+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusCreated)
		_, _ = io.Copy(w, r.Body)
	})
	grpc := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a REST callback reached the gRPC server") })
	client := callbackHTTP(t, NewCallbackDoor(rest, grpc), thisPass)

	body := bytes.Repeat([]byte("0123456789abcdef"), 1<<18) // 4 MiB, above every window and buffer on the way
	req, err := http.NewRequestWithContext(callbackContext(t), http.MethodPost, "http://pnode/api/entity?a=b", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("failed to build the request: %v", err)
	}
	req.Header["x-TX-token"] = []string{thisPass}
	req.Header.Set("Authorization", "Bearer m2m")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("answered %d bytes, %v; want the %d sent", len(got), err, len(body))
	}
	if want := "POST /api/entity?a=b " + thisPass + " Bearer m2m"; resp.StatusCode != http.StatusCreated || resp.Header.Get("Seen") != want {
		t.Errorf("status %d, seen %q; want 201, %q", resp.StatusCode, resp.Header.Get("Seen"), want)
	}
}

func TestCallbackDoor_GRPCUnaryAndStream(t *testing.T) {
	s := googlegrpc.NewServer()
	cyodapb.RegisterCloudEventsServiceServer(s, echoServer{})
	h, closeBridge := GRPCOverHTTP(s, anyCaller)
	t.Cleanup(closeBridge)
	t.Cleanup(s.Stop)
	rest := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a gRPC callback reached the REST handler") })
	client := cyodapb.NewCloudEventsServiceClient(callbackClient(t, NewCallbackDoor(rest, http.HandlerFunc(h.ServeCallback)), thisPass))
	ctx := metadata.AppendToOutgoingContext(callbackContext(t), "tx-token", thisPass)

	ce, err := client.EntityManage(ctx, &cepb.CloudEvent{Id: "one"})
	if err != nil || ce.Id != "one" || ce.Source != thisPass {
		t.Errorf("entityManage = %v, %v; want the request echoed with its pass", ce, err)
	}

	stream, err := client.EntitySearchCollection(ctx, &cepb.CloudEvent{Id: "many"})
	if err != nil {
		t.Fatalf("entitySearchCollection: %v", err)
	}
	for i := range echoCount {
		if ce, err := stream.Recv(); err != nil || ce.Id != "many" {
			t.Fatalf("message %d = %v, %v", i, ce, err)
		}
	}
	if _, err := stream.Recv(); err != io.EOF {
		t.Errorf("after the last message: %v, want EOF", err)
	}
}

// Callbacks whose handlers read nothing hold up neither the body of another
// callback nor the frames that arrive.
func TestCallbackDoor_SlowCallbacksHoldUpNothing(t *testing.T) {
	const slowCallbacks = 3
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		rest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				<-release
			}
			n, err := io.Copy(io.Discard, r.Body)
			if err != nil || n != r.ContentLength {
				t.Errorf("%s: read %d of %d bytes, %v", r.URL.Path, n, r.ContentLength, err)
			}
		})
		pnode, cnode := callbackConn(t)
		t.Cleanup(NewCallbackDoor(rest, rest).Serve(pnode, thisPass))
		transport := h2cTransport(cnode)
		ctx := callbackContext(t)
		send := func(path string, size int) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://pnode"+path, bytes.NewReader(make([]byte, size)))
			if err != nil {
				return err
			}
			req.Header.Set("X-Tx-Token", thisPass)
			resp, err := transport.RoundTrip(req)
			if err != nil {
				return err
			}
			return resp.Body.Close()
		}
		// The first request makes the connection the others share.
		if err := send("/fast", 1); err != nil {
			t.Fatalf("the first callback: %v", err)
		}
		slow := make(chan error, slowCallbacks)
		for range slowCallbacks {
			go func() { slow <- send("/slow", 4<<20) }()
		}
		synctest.Wait() // each has sent all it may
		if err := send("/fast", 16<<10); err != nil {
			t.Errorf("a callback beside slow ones: %v", err)
		}
		close(release)
		for range slowCallbacks {
			if err := <-slow; err != nil {
				t.Errorf("a slow callback: %v", err)
			}
		}
	})
}

// What net/http has to say about the connection goes to the server's log.
func TestCallbackDoor_BrokenConnectionIsLogged(t *testing.T) {
	logs := captureLogs(t)
	pnode, cnode := callbackConn(t)
	t.Cleanup(NewCallbackDoor(http.NotFoundHandler(), http.NotFoundHandler()).Serve(pnode, thisPass))
	// The greeting, then a DATA frame for a request that was never made.
	frames := "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n" + "\x00\x00\x00\x04\x00\x00\x00\x00\x00" + "\x00\x00\x00\x00\x00\x00\x00\x00\x01"
	if _, err := io.WriteString(cnode, frames); err != nil {
		t.Fatalf("failed to write the frames: %v", err)
	}
	ctx := callbackContext(t)
	for len(logs.lines("WARN")) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("no WARN line")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if line := logs.lines("WARN")[0]; !strings.Contains(line, "callout-stream") {
		t.Errorf("logged %q, want the connection named", line)
	}
}

// The end of the try ends the connection and the contexts of the callbacks
// still running, and leaves no goroutine: synctest.Test fails on one.
func TestCallbackDoor_StopEndsCallbacks(t *testing.T) {
	for name, contentType := range map[string]string{"REST": "application/json", "gRPC": "application/grpc"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				running, ended := make(chan struct{}), make(chan struct{})
				h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					close(running)
					<-r.Context().Done()
					close(ended)
				})
				pnode, cnode := callbackConn(t)
				stop := NewCallbackDoor(h, h).Serve(pnode, thisPass)
				transport := h2cTransport(cnode)
				answered := make(chan error, 1)
				go func() {
					req, _ := http.NewRequest(http.MethodPost, "http://pnode/x", nil)
					req.Header.Set("Content-Type", contentType)
					req.Header.Set("X-Tx-Token", thisPass)
					req.Header.Set("Tx-Token", thisPass)
					_, err := transport.RoundTrip(req)
					answered <- err
				}()
				<-running
				stop()
				<-ended
				if err := pnode.Feed([]byte("x")); err != net.ErrClosed {
					t.Errorf("Feed after stop: %v, want net.ErrClosed", err)
				}
				stop() // a second call does nothing
				_ = cnode.Close()
				if err := <-answered; err == nil {
					t.Error("the abandoned callback was answered")
				}
			})
		})
	}
}

// A try may end before its compute node has said anything.
func TestCallbackDoor_StopWithoutACallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pnode, _ := callbackConn(t)
		NewCallbackDoor(http.NotFoundHandler(), http.NotFoundHandler()).Serve(pnode, thisPass)()
		if err := pnode.Feed([]byte("x")); err != net.ErrClosed {
			t.Errorf("Feed after stop: %v, want net.ErrClosed", err)
		}
	})
}

// A Check on the HTTP port must bring its message within seconds. A callback has
// shown its pass and may take its time.
func TestCallbackDoor_SlowHealthCheckIsAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := googlegrpc.NewServer()
		grpc_health_v1.RegisterHealthServer(s, grpchealth.NewServer())
		bridge, closeBridge := GRPCOverHTTP(s, anyCaller)
		pnode, cnode := callbackConn(t)
		stop := NewCallbackDoor(http.NotFoundHandler(), http.HandlerFunc(bridge.ServeCallback)).Serve(pnode, thisPass)
		body, message := io.Pipe()
		go func() {
			time.Sleep(time.Minute)
			_, _ = message.Write(make([]byte, 5))
			_ = message.Close()
		}()
		req, _ := http.NewRequest(http.MethodPost, "http://pnode"+grpc_health_v1.Health_Check_FullMethodName, body)
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("Tx-Token", thisPass)
		resp, err := h2cTransport(cnode).RoundTrip(req)
		if err != nil {
			t.Fatalf("callback: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if got := resp.Trailer.Get("Grpc-Status"); got != "0" {
			t.Errorf("status %q, want 0", got)
		}
		closeBridge()
		s.Stop()
		stop()
		_ = cnode.Close()
	})
}

// The headers are held before the pass is checked.
func TestCallbackDoor_LimitsHeaders(t *testing.T) {
	for fields, want := range map[int]string{6: "404", 7: "431 or refused by the client"} { // of 10 KiB each
		var ran atomic.Bool
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			ran.Store(true)
			w.WriteHeader(http.StatusNotFound)
		})
		req, err := http.NewRequestWithContext(callbackContext(t), http.MethodGet, "http://pnode/x", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Tx-Token", thisPass)
		for range fields {
			req.Header.Add("X-Field", strings.Repeat("a", 10<<10))
		}
		resp, err := callbackHTTP(t, NewCallbackDoor(h, h), thisPass).Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if ran.Load() != (fields == 6) {
			t.Errorf("%d KiB of headers: %v, %v; want %s", fields*10, resp, err, want)
		}
	}
}

// Nothing but the try bounds the connection: neither the wait for the first
// callback nor a callback itself.
func TestCallbackDoor_NoTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(time.Hour)
			w.WriteHeader(http.StatusNoContent)
		})
		pnode, cnode := callbackConn(t)
		stop := NewCallbackDoor(h, h).Serve(pnode, thisPass)
		transport := h2cTransport(cnode)
		for range 2 {
			time.Sleep(time.Hour)
			req, _ := http.NewRequest(http.MethodGet, "http://pnode/x", nil)
			req.Header.Set("X-Tx-Token", thisPass)
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatalf("callback: %v", err)
			}
			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("status %d, want 204", resp.StatusCode)
			}
		}
		stop()
		_ = cnode.Close()
	})
}
