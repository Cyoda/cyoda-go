package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/common"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

func serveGRPC(cfg *app.Config) { cfg.HTTP.ServeGRPC = true }

// startServers runs the binary's servers and returns the address of the HTTP
// port. stop starts the shutdown and returns when it is complete; the test's
// end calls it as well.
func startServers(t *testing.T, configure ...func(*app.Config)) (httpAddr string, stop func()) {
	t.Helper()
	a, cfg, ls := newRunServersFixture(t, configure...)
	return ls.http.Addr().String(), run(t, a, cfg, ls)
}

// run is startServers for servers that are already set up.
func run(t *testing.T, a *app.App, cfg app.Config, ls serverListeners) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runServers(ctx, a, cfg, ls, a.DrainScheduler) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("runServers: %v", err)
			}
		case <-time.After(time.Minute):
			t.Error("the servers did not stop within a minute")
		}
	})
	t.Cleanup(stop)
	return stop
}

func dialGRPC(t *testing.T, addr string, opts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	conn, err := grpc.NewClient("passthrough:///"+addr, opts...)
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func event(t *testing.T, eventType string, payload map[string]any) *cepb.CloudEvent {
	t.Helper()
	ce, err := internalgrpc.NewCloudEvent(eventType, payload)
	if err != nil {
		t.Fatalf("build %s: %v", eventType, err)
	}
	return ce
}

// member is a compute node joined on conn.
type member struct {
	stream   grpc.BidiStreamingClient[cepb.CloudEvent, cepb.CloudEvent]
	callouts chan string // the request id of each processor callout
	ended    chan error
}

func joinMember(t *testing.T, conn *grpc.ClientConn) *member {
	t.Helper()
	stream, err := cyodapb.NewCloudEventsServiceClient(conn).StartStreaming(t.Context())
	if err != nil {
		t.Fatalf("startStreaming: %v", err)
	}
	if err := stream.Send(event(t, internalgrpc.CalculationMemberJoinEvent, map[string]any{"id": "join", "tags": []string{"t"}})); err != nil {
		t.Fatalf("send the join: %v", err)
	}
	if greet, err := stream.Recv(); err != nil || greet.Type != internalgrpc.CalculationMemberGreetEvent {
		t.Fatalf("the greet: %v, %v", greet, err)
	}
	m := &member{stream: stream, callouts: make(chan string, 1), ended: make(chan error, 1)}
	go func() {
		for {
			ce, err := stream.Recv()
			if err != nil {
				m.ended <- err
				return
			}
			if ce.Type != internalgrpc.EntityProcessorCalculationRequest {
				continue
			}
			var request struct{ RequestID string }
			_ = json.Unmarshal([]byte(ce.GetTextData()), &request)
			m.callouts <- request.RequestID
		}
	}()
	return m
}

// answer waits for a callout and answers it.
func (m *member) answer(t *testing.T) {
	t.Helper()
	select {
	case id := <-m.callouts:
		if err := m.stream.Send(event(t, internalgrpc.EntityProcessorCalculationResponse, map[string]any{"requestId": id, "success": true})); err != nil {
			t.Errorf("send the answer: %v", err)
		}
	case err := <-m.ended:
		t.Errorf("the member's stream ended: %v", err)
	case <-time.After(20 * time.Second):
		t.Error("no callout within 20s")
	}
}

// rest sends a REST request over HTTP/1.1 and returns the body of its 200.
func rest(t *testing.T, method, url, body string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(testContext(t), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || resp.ProtoMajor != 1 {
		t.Fatalf("%s %s: %s %s %s, %v", method, url, resp.Proto, resp.Status, answer, err)
	}
	return string(answer)
}

// setUpModel makes model "order", whose entities run a processor of the member
// when they are created.
func setUpModel(t *testing.T, httpAddr string) {
	t.Helper()
	base := "http://" + httpAddr + "/model"
	rest(t, http.MethodPost, base+"/import/JSON/SAMPLE_DATA/order/1", `{"n":1,"s":"x"}`)
	rest(t, http.MethodPut, base+"/order/1/lock", "")
	rest(t, http.MethodPost, base+"/order/1/workflow/import", `{"importMode":"REPLACE","workflows":[{
		"version":"1.1","name":"wf","initialState":"NONE","active":true,"states":{
			"NONE":{"transitions":[{"name":"init","next":"DONE","manual":false,"processors":[
				{"type":"externalized","name":"p","executionMode":"SYNC","config":{"attachEntity":true,"calculationNodesTags":"t"}}]}]},
			"DONE":{}}}]}`)
}

// createOrder creates an entity with entityManage and returns its id.
func createOrder(ctx context.Context, conn *grpc.ClientConn, request *cepb.CloudEvent) (id string, err error) {
	ce, err := cyodapb.NewCloudEventsServiceClient(conn).EntityManage(ctx, request)
	if err != nil {
		return "", err
	}
	var answer struct {
		Success         bool
		TransactionInfo struct{ EntityIDs []string }
	}
	if err := json.Unmarshal([]byte(ce.GetTextData()), &answer); err != nil {
		return "", err
	}
	if !answer.Success || len(answer.TransactionInfo.EntityIDs) != 1 {
		return "", status.Errorf(codes.Unknown, "answered %s", ce.GetTextData())
	}
	return answer.TransactionInfo.EntityIDs[0], nil
}

func orderRequest(t *testing.T) *cepb.CloudEvent { return orderWith(t, map[string]any{"n": 1}) }

func orderWith(t *testing.T, data map[string]any) *cepb.CloudEvent {
	t.Helper()
	return event(t, internalgrpc.EntityCreateRequest, map[string]any{
		"id": "create", "dataFormat": "JSON",
		"payload": map[string]any{"model": map[string]any{"name": "order", "version": 1}, "data": data},
	})
}

func TestHTTPServer_ServesGRPC(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		addr, _ := startServers(t)
		_, err := grpc_health_v1.NewHealthClient(dialGRPC(t, addr)).Check(testContext(t), &grpc_health_v1.HealthCheckRequest{})
		if status.Code(err) != codes.Unavailable {
			t.Errorf("Check: %v, want Unavailable", err)
		}
		rest(t, http.MethodGet, "http://"+addr+"/health", "")
	})

	t.Run("on", func(t *testing.T) {
		addr, _ := startServers(t, serveGRPC)
		conn := dialGRPC(t, addr)
		health, err := grpc_health_v1.NewHealthClient(conn).Check(testContext(t), &grpc_health_v1.HealthCheckRequest{})
		if err != nil || health.Status != grpc_health_v1.HealthCheckResponse_SERVING {
			t.Errorf("Check: %v, %v, want SERVING", health, err)
		}
		setUpModel(t, addr)
		compute := dialGRPC(t, addr)
		m := joinMember(t, compute)
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			m.answer(t)
		}()
		id, err := createOrder(testContext(t), conn, orderRequest(t))
		if err != nil {
			t.Fatalf("entityManage: %v", err)
		}
		<-answered
		if entity := rest(t, http.MethodGet, "http://"+addr+"/entity/"+id, ""); !strings.Contains(entity, `"DONE"`) {
			t.Errorf("the entity is %s, want state DONE", entity)
		}
		_ = compute.Close() // a member that stays holds up the shutdown
	})

	t.Run("on, REST over HTTP/2", func(t *testing.T) {
		addr, _ := startServers(t, serveGRPC)
		resp, err := h2cClient(t).Get("http://" + addr + "/health")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
			t.Errorf("answered %s %s, want 200 over HTTP/2", resp.Proto, resp.Status)
		}
	})

	t.Run("on, without a token", func(t *testing.T) {
		addr, _ := startServers(t, serveGRPC, withJWT(t))
		conn := dialGRPC(t, addr)
		if _, err := grpc_health_v1.NewHealthClient(conn).Check(testContext(t), &grpc_health_v1.HealthCheckRequest{}); err != nil {
			t.Errorf("Check: %v, want it to need no token", err)
		}
		client := cyodapb.NewCloudEventsServiceClient(conn)
		if _, err := client.EntityManage(testContext(t), &cepb.CloudEvent{}); status.Code(err) != codes.Unauthenticated {
			t.Errorf("entityManage: %v, want Unauthenticated", err)
		}
		stream, err := client.StartStreaming(testContext(t))
		if err == nil {
			_, err = stream.Recv()
		}
		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("startStreaming: %v, want Unauthenticated", err)
		}
	})
}

// openCall sends the header of a gRPC request whose body never ends, and returns
// the answer's status and message.
func openCall(t *testing.T, addr, method, authorization string) (code, message string) {
	t.Helper()
	body, end := io.Pipe()
	t.Cleanup(func() { _ = end.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+method, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := h2cClient(t).Do(req)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("%s: read the answer: %v", method, err)
	}
	status := resp.Trailer
	if status.Get("Grpc-Status") == "" {
		status = resp.Header // an answer of nothing but its status
	}
	return status.Get("Grpc-Status"), status.Get("Grpc-Message")
}

// The gRPC server reads the whole message of a unary call before its
// interceptors run. A caller without a valid token must not be waited for.
func TestHTTPServer_RefusesAnOpenGRPCRequestAtOnce(t *testing.T) {
	addr, _ := startServers(t, serveGRPC, withJWT(t))
	for _, method := range []string{
		cyodapb.CloudEventsService_EntityManage_FullMethodName,
		cyodapb.CloudEventsService_StartStreaming_FullMethodName,
		grpc_health_v1.Health_Watch_FullMethodName,
	} {
		for name, authorization := range map[string]string{
			"no token":       "",
			"an empty token": "Bearer ",
			"a bad token":    "Bearer eyJhbGciOiJSUzI1NiJ9.e30.c2ln",
		} {
			t.Run(method+" with "+name, func(t *testing.T) {
				code, message := openCall(t, addr, method, authorization)
				if code != "16" || message != "authentication%20failed" {
					t.Errorf("answered %s %q, want Unauthenticated as on the gRPC port", code, message)
				}
			})
		}
	}
}

// Check needs no token, so its message has a short time to arrive and may not be
// large. The server's own read timeout is five minutes.
func TestHTTPServer_LimitsAnOpenHealthCheck(t *testing.T) {
	t.Parallel() // it takes the five seconds a message has
	addr, _ := startServers(t, serveGRPC, withJWT(t))
	start := time.Now()
	code, _ := openCall(t, addr, grpc_health_v1.Health_Check_FullMethodName, "") // fails if it takes a minute
	if took := time.Since(start); code != "4" || took < 4*time.Second {
		t.Errorf("a message that never comes: status %q after %v, want DeadlineExceeded after 5s", code, took)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+grpc_health_v1.Health_Check_FullMethodName,
		io.MultiReader(strings.NewReader("\x00\x00\x10\x00\x00"), strings.NewReader(strings.Repeat("a", 1<<20))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	resp, err := h2cClient(t).Do(req)
	if err != nil {
		t.Fatalf("Check with a large message: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if code := resp.Trailer.Get("Grpc-Status"); code != "8" {
		t.Errorf("a message of 1 MiB: status %q, want ResourceExhausted", code)
	}

	health, err := grpc_health_v1.NewHealthClient(dialGRPC(t, addr)).Check(testContext(t), &grpc_health_v1.HealthCheckRequest{})
	if err != nil || health.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Errorf("Check: %v, %v, want SERVING", health, err)
	}
}

func withJWT(t *testing.T) func(*app.Config) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return func(cfg *app.Config) {
		cfg.IAM.Mode = "jwt"
		cfg.IAM.JWTSigningKey = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
		cfg.IAM.JWTIssuer = "cyoda"
		cfg.IAM.JWTExpiry = 3600
	}
}

// h2cClient sends every request over one cleartext HTTP/2 connection, as a load
// balancer does. A request that takes a minute fails.
func h2cClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{Protocols: new(http.Protocols)}
	tr.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: time.Minute}
}

// The server's read and write timeouts would cut a member's stream.
func TestHTTPServer_StreamOutlivesTheReadTimeout(t *testing.T) {
	t.Parallel() // it waits for the limits to pass
	const limit = 3 * time.Second
	a, cfg, ls := newRunServersFixture(t, serveGRPC, func(cfg *app.Config) {
		cfg.HTTP.ReadTimeout, cfg.HTTP.WriteTimeout = limit, limit
	})
	// The REST requests of the set-up go to a server without the limits.
	unlimited := httptest.NewServer(a.Handler())
	defer unlimited.Close()
	setUpModel(t, unlimited.Listener.Addr().String())
	run(t, a, cfg, ls)
	addr := ls.http.Addr().String()
	compute := dialGRPC(t, addr)
	m := joinMember(t, compute)
	time.Sleep(limit + time.Second)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		m.answer(t)
	}()
	if _, err := createOrder(testContext(t), dialGRPC(t, addr), orderRequest(t)); err != nil {
		t.Errorf("a create after the limits: %v", err)
	}
	<-answered
	_ = compute.Close()
}

// TestRunServers_DrainsGRPCOnTheHTTPPort shuts servers down with gRPC in use on
// the HTTP port. Each case waits for the drain's time to be up, so they run side
// by side, each with servers of its own. They share the log, in which none may
// leave an error, such as that the HTTP server reached its own, later limit.
func TestRunServers_DrainsGRPCOnTheHTTPPort(t *testing.T) {
	records := captureLog(t, slog.LevelDebug, func() {
		t.Run("cases", func(t *testing.T) { // returns when all of them have ended
			t.Run("a routine restart", func(t *testing.T) {
				t.Parallel()
				testRoutineRestart(t)
			})
			for name, tc := range unreadAnswers {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					addr, stop := startServers(t, tc.configure(t)...)
					blocking := time.Now()
					tc.block(t, addr)
					stopping := time.Now()
					stop()
					// The time of an answer starts while block runs.
					if took := time.Since(blocking); took < tc.held {
						t.Errorf("the servers had stopped %v after the request, want at least %v", took, tc.held)
					}
					// Far more than it takes, for a slow machine. What holds the
					// HTTP server up to its own limit is in the log.
					if took := time.Since(stopping); took >= tc.held+30*time.Second {
						t.Errorf("the shutdown took %v, want about %v", took, tc.held)
					}
				})
			}
		})
	})
	for _, r := range records {
		// The member that stopped reading leaves a callout without an answer. The
		// stop ends the member's stream and the call that waits for the callout
		// at once. If the stream ends first, the callout is logged as lost.
		if r["level"] == "ERROR" && r["msg"] != "member disconnected mid-dispatch" {
			t.Errorf("logged at ERROR: %v", r)
		}
	}
}

// A call in progress on the HTTP port ends well, a member that does not leave is
// cut off when the drain's time is up, and clients that keep calling are refused.
func testRoutineRestart(t *testing.T) {
	addr, stop := startServers(t, serveGRPC)
	setUpModel(t, addr)
	m := joinMember(t, dialGRPC(t, addr))
	created := make(chan error, 1)
	creator, request := dialGRPC(t, addr), orderRequest(t)
	go func() {
		_, err := createOrder(t.Context(), creator, request)
		created <- err
	}()
	callout := <-m.callouts

	probe := grpc_health_v1.NewHealthClient(dialGRPC(t, addr))
	if _, err := probe.Check(testContext(t), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	stopped, refused := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		stop()
	}()
	var calls sync.WaitGroup
	calls.Go(func() {
		signal := sync.OnceFunc(func() { close(refused) })
		for {
			select {
			case <-stopped:
				return
			case <-time.After(time.Millisecond):
			}
			_, err := probe.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
			if err == nil {
				continue
			}
			if status.Code(err) != codes.Unavailable {
				t.Errorf("a call during the shutdown: %v, want Unavailable", err)
			}
			signal()
		}
	})

	<-refused
	m.callouts <- callout
	m.answer(t)
	if err := <-created; err != nil {
		t.Errorf("the call in progress: %v", err)
	}
	if err := <-m.ended; status.Code(err) != codes.Unavailable {
		t.Errorf("the member's stream ended with %v, want Unavailable", err)
	}
	<-stopped
	calls.Wait()
}

// A client that leaves an answer unread is cut off when the drain's time is up,
// as on the gRPC port, or before that if it is not verified. It does not hold up
// the HTTP server to its own limit, which would be an error in the log.
var unreadAnswers = map[string]struct {
	configure func(t *testing.T) []func(*app.Config)
	// block returns once the server cannot write on.
	block func(t *testing.T, addr string)
	held  time.Duration // how long that holds up the shutdown
}{
	"a client without a token and a window of one byte": {
		func(t *testing.T) []func(*app.Config) { return []func(*app.Config){serveGRPC, withJWT(t)} },
		func(t *testing.T, addr string) {
			client := h2cClient(t)
			client.Transport.(*http.Transport).HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 1}
			client.Timeout = 0
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				"http://"+addr+grpc_health_v1.Health_Check_FullMethodName, strings.NewReader("\x00\x00\x00\x00\x00"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/grpc")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			t.Cleanup(func() { _ = resp.Body.Close() })
		},
		common.UnverifiedTime,
	},
	"a member that stopped reading": {
		func(*testing.T) []func(*app.Config) { return []func(*app.Config){serveGRPC} },
		func(t *testing.T, addr string) {
			setUpModel(t, addr)
			const window = 64 << 10 // the least that gRPC takes
			used := make(chan struct{})
			conn := dialGRPC(t, addr, grpc.WithInitialWindowSize(window),
				grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
					c, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
					return &signalConn{Conn: c, left: window, reached: used}, err
				}))
			stream, err := cyodapb.NewCloudEventsServiceClient(conn).StartStreaming(t.Context())
			if err != nil {
				t.Fatalf("startStreaming: %v", err)
			}
			if err := stream.Send(event(t, internalgrpc.CalculationMemberJoinEvent, map[string]any{"id": "join", "tags": []string{"t"}})); err != nil {
				t.Fatalf("send the join: %v", err)
			}
			if _, err := stream.Recv(); err != nil {
				t.Fatalf("the greet: %v", err)
			}
			// The callout carries an entity many times larger than the stream's
			// window, which opens again only when the member reads.
			creator, request := dialGRPC(t, addr), orderWith(t, map[string]any{"s": strings.Repeat("x", 2<<20)})
			go func() { _, _ = createOrder(t.Context(), creator, request) }()
			select {
			case <-used:
			case <-time.After(20 * time.Second):
				t.Fatal("the callout did not fill the window within 20s")
			}
		},
		shutdownDrainBudget,
	},
}

// signalConn closes reached when left more bytes have been read from it.
type signalConn struct {
	net.Conn
	left    int
	reached chan struct{}
}

func (c *signalConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.left > 0 && c.left <= n {
		close(c.reached)
	}
	c.left -= n
	return n, err
}

// A client that is gone does not end its requests, whose time limits are
// lifted. The gRPC port finds out by a ping, and so does this one.
func TestAPIServer_SilentHTTP2PeerIsClosed(t *testing.T) {
	cfg := app.DefaultConfig()
	cfg.HTTP.ServeGRPC = true
	cfg.GRPC.KeepAliveInterval, cfg.GRPC.KeepAliveTimeout = 1, 1
	conn, err := net.Dial("tcp", serveOn(t, newAPIServer(http.NotFoundHandler(), cfg)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The preface and an empty SETTINGS frame; no ping is answered.
	if _, err := io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute)) // half the server's idle timeout
	if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the connection is open after a minute")
	}
}

// The HTTP port that serves gRPC takes many requests over one connection, and
// their headers before it knows the caller.
func TestAPIServer_HeaderLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		serveGRPC bool
		kib       int
		served    bool
	}{
		"gRPC, below": {true, 60, true},
		"gRPC, above": {true, 70, false},
		"no gRPC":     {false, 500, true},
	} {
		start := func(t *testing.T) (addr string, served *atomic.Bool) {
			cfg := app.DefaultConfig()
			cfg.HTTP.ServeGRPC = tc.serveGRPC
			served = new(atomic.Bool)
			return serveOn(t, newAPIServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Store(true) }), cfg)), served
		}
		t.Run(name+", HTTP/1.1", func(t *testing.T) {
			addr, served := start(t)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			for range tc.kib / 10 {
				req.Header.Add("X-Field", strings.Repeat("a", 10<<10))
			}
			resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
			switch {
			case err == nil:
				_ = resp.Body.Close()
				if refused := resp.StatusCode == http.StatusRequestHeaderFieldsTooLarge; refused == tc.served {
					t.Errorf("answered %d", resp.StatusCode)
				}
			case !tc.served && (errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)):
				// The server closes the connection half a second after its answer,
				// with a part of the header unread. A slower client loses the answer.
			default:
				t.Error(err)
			}
			if served.Load() != tc.served {
				t.Errorf("served = %v, want %v", served.Load(), tc.served)
			}
		})
		if !tc.serveGRPC {
			continue
		}
		// Go's client refuses such a header itself once it knows the server's limit.
		t.Run(name+", HTTP/2", func(t *testing.T) {
			addr, served := start(t)
			c := newUnreadingClient(t, addr, 1<<20)
			go c.read()
			c.request(nil, tc.kib/4, getFields("/", "x-field", strings.Repeat("a", 4<<10-100))...)
			for f := range c.frames {
				if f.kind == frameReset {
					t.Fatal("the request was reset")
				}
				if f.kind != frameHeaders {
					continue
				}
				if refused := bytes.Contains(f.payload, []byte("431")); refused == tc.served || served.Load() != tc.served {
					t.Errorf("answered 431 = %v, served = %v, want served = %v", refused, served.Load(), tc.served)
				}
				return
			}
			t.Error("the server closed the connection")
		})
	}
}

// A load balancer sends the requests of many clients over one connection.
func TestAPIServer_UnreadRequestsDoNotHoldUpOthers(t *testing.T) {
	cfg := app.DefaultConfig()
	cfg.HTTP.ServeGRPC = true
	release, waiting := make(chan struct{}), make(chan struct{})
	client := h2cClient(t)
	url := "http://" + serveOn(t, newAPIServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unread" {
			waiting <- struct{}{}
			<-release
			return
		}
		_, _ = io.Copy(w, r.Body)
	}), cfg))
	post := func(path string) (int, error) {
		resp, err := client.Post(url+path, "text/plain", strings.NewReader(strings.Repeat("x", 2<<20)))
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		n, err := io.Copy(io.Discard, resp.Body)
		return int(n), err
	}
	var unread sync.WaitGroup
	for range 8 {
		unread.Go(func() { _, _ = post("/unread") })
		<-waiting
	}
	time.Sleep(200 * time.Millisecond) // for their bodies to fill what they may
	if n, err := post("/read"); err != nil || n != 2<<20 {
		t.Errorf("another request: %d bytes answered, %v, want all 2 MiB", n, err)
	}
	close(release)
	unread.Wait()
}
