package endpoint_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// afterWork says ready, takes the work and does the rest.
func afterWork(rest func(calloutServer) error) func(calloutServer) error {
	return func(s calloutServer) error {
		if err := sendReady(s); err != nil {
			return err
		}
		if _, err := s.Recv(); err != nil {
			return err
		}
		return rest(s)
	}
}

// send is a compute node that sends f after the work and then waits.
func send(f *cyodapb.CalloutFrame) func(calloutServer) error {
	return afterWork(func(s calloutServer) error {
		if err := s.Send(f); err != nil {
			return err
		}
		<-s.Context().Done()
		return nil
	})
}

func appFailed(reason cyodapb.AppFailed_Reason, httpStatus int32) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_AppFailed{AppFailed: &cyodapb.AppFailed{Reason: reason, Status: httpStatus}}}
}

func notDelivered() *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_NotDelivered{NotDelivered: &cyodapb.NotDelivered{}}}
}

func tunnel(p []byte) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}}
}

// eventFilling returns an event whose frame has size bytes on the stream.
func eventFilling(t *testing.T, size int, frame func(*cepb.CloudEvent) *cyodapb.CalloutFrame) *cepb.CloudEvent {
	t.Helper()
	ce := event(strings.Repeat("x", size-100))
	missing := size - proto.Size(frame(ce))
	ce = event(strings.Repeat("x", size-100+missing))
	if got := proto.Size(frame(ce)); got != size {
		t.Fatalf("the frame has %d bytes, want %d", got, size)
	}
	return ce
}

func workFrame(ce *cepb.CloudEvent) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Work{Work: ce}}
}

func answerFrame(ce *cepb.CloudEvent) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Answer{Answer: ce}}
}

func TestDeliver_EachFrameGivesItsDelivery(t *testing.T) {
	lost := internalgrpc.Delivery{Lost: true}
	for name, tc := range map[string]struct {
		serve func(calloutServer) error
		want  internalgrpc.Delivery
	}{
		"answer": {send(answerFrame(event("done"))), internalgrpc.Delivery{Answer: event("done")}},
		"answer and end": {afterWork(func(s calloutServer) error { return sendAnswer(s, "done") }),
			internalgrpc.Delivery{Answer: event("done")}},
		"not delivered": {send(notDelivered()), internalgrpc.Delivery{NotDelivered: true}},
		"application's status": {send(appFailed(cyodapb.AppFailed_STATUS, 502)),
			internalgrpc.Delivery{AppFailed: true, Reason: cyodapb.AppFailed_STATUS, Status: 502}},
		"application's answer not JSON": {send(appFailed(cyodapb.AppFailed_NOT_JSON, 0)),
			internalgrpc.Delivery{AppFailed: true, Reason: cyodapb.AppFailed_NOT_JSON}},
		"unknown frame":      {send(&cyodapb.CalloutFrame{}), lost},
		"ready again":        {send(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Ready{Ready: &cyodapb.Ready{}}}), lost},
		"work from the node": {send(workFrame(event("yours"))), lost},
		"a callback without a pass": {
			send(tunnel([]byte("PRI"))), lost},
		"ended":             {afterWork(func(calloutServer) error { return nil }), lost},
		"ended with status": {afterWork(func(calloutServer) error { return status.Error(codes.ResourceExhausted, "no") }), lost},
	} {
		t.Run(name, func(t *testing.T) {
			lis := startCnode(t, tc.serve)
			c := newClient(t, endpoint.Options{Callbacks: func(net.Conn, string) func() {
				t.Error("callbacks served for a callout without a pass")
				return func() {}
			}})
			s := open(t, c, lis.url())
			defer s.Close()
			got := s.Deliver(within(t, patience), event("work"), "")
			if !proto.Equal(got.Answer, tc.want.Answer) {
				t.Errorf("Answer = %v, want %v", got.Answer, tc.want.Answer)
			}
			got.Answer, tc.want.Answer = nil, nil
			if got != tc.want {
				t.Errorf("Delivery = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestDeliver_WorkReachesTheCnodeUnchanged(t *testing.T) {
	received := make(chan *cyodapb.CalloutFrame, 1)
	lis := startCnode(t, func(s calloutServer) error {
		if err := sendReady(s); err != nil {
			return err
		}
		f, err := s.Recv()
		if err != nil {
			return err
		}
		received <- f
		return sendAnswer(s, "ok")
	})
	s := open(t, newClient(t, endpoint.Options{}), lis.url())
	defer s.Close()
	s.Deliver(within(t, patience), event("work"), "")
	if got := await(t, received); !proto.Equal(got, workFrame(event("work"))) {
		t.Errorf("the compute node got %v", got)
	}
}

func TestDeliver_TheLargestMessagesPass(t *testing.T) {
	work := eventFilling(t, calloutstream.MaxMessage, workFrame)
	answer := eventFilling(t, calloutstream.MaxMessage, answerFrame)
	lis := startCnode(t, afterWork(func(s calloutServer) error { return s.Send(answerFrame(answer)) }),
		grpc.MaxSendMsgSize(2*calloutstream.MaxMessage))
	s := open(t, newClient(t, endpoint.Options{}), lis.url())
	defer s.Close()
	if del := s.Deliver(within(t, patience), work, ""); !proto.Equal(del.Answer, answer) {
		t.Errorf("no answer: Lost %v, AppFailed %v, NotDelivered %v", del.Lost, del.AppFailed, del.NotDelivered)
	}
}

// An answer that is too large is the application's failure and would repeat on
// every compute node.
func TestDeliver_AnswerOverTheLimit(t *testing.T) {
	answer := eventFilling(t, calloutstream.MaxMessage+1, answerFrame)
	lis := startCnode(t, send(answerFrame(answer)), grpc.MaxSendMsgSize(2*calloutstream.MaxMessage))
	s := open(t, newClient(t, endpoint.Options{}), lis.url())
	defer s.Close()
	want := internalgrpc.Delivery{AppFailed: true, Reason: cyodapb.AppFailed_TOO_LARGE}
	if del := s.Deliver(within(t, patience), event("work"), ""); del != want {
		t.Errorf("Delivery = %+v, want %+v", del, want)
	}
}

func TestDeliver_StreamBrokenBeforeTheWork(t *testing.T) {
	for name, end := range map[string]func(calloutServer) error{
		"ended":        func(calloutServer) error { return nil },
		"out of order": func(s calloutServer) error { return sendAnswer(s, "early") },
		"too large":    func(s calloutServer) error { return s.Send(tunnel(make([]byte, calloutstream.MaxMessage+1))) },
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			lis := startCnode(t, func(s calloutServer) error {
				if err := sendReady(s); err != nil {
					return err
				}
				return end(s)
			}, grpc.MaxSendMsgSize(2*calloutstream.MaxMessage))
			c := newClient(t, endpoint.Options{})
			s := open(t, c, lis.url())
			await(t, endpoint.Ended(s))
			want := internalgrpc.Delivery{NotDelivered: true}
			if del := s.Deliver(within(t, patience), event("work"), ""); del != want {
				t.Errorf("Delivery = %+v, want %+v", del, want)
			}
			s.Close()
			if got := logs.String(); !strings.Contains(got, "callout stream failed") {
				t.Errorf("the cause is not logged: %s", got)
			}
			open(t, c, lis.url()).Close()
			if got := lis.accepted.Load(); got != 2 {
				t.Errorf("%d connections, want 2: the broken one is not used again", got)
			}
		})
	}
}

func TestDeliver_ServerGoneAfterTheWork(t *testing.T) {
	lis := listen(t, "127.0.0.1:0")
	var gs *grpc.Server
	started := make(chan struct{})
	gs = serveCnode(t, lis, func(s calloutServer) error {
		<-started
		return afterWork(func(s calloutServer) error { go gs.Stop(); <-s.Context().Done(); return nil })(s)
	})
	close(started)
	logs := captureLogs(t)
	s := open(t, newClient(t, endpoint.Options{}), lis.url())
	defer s.Close()
	want := internalgrpc.Delivery{Lost: true}
	if del := s.Deliver(within(t, patience), event("work"), ""); del != want {
		t.Errorf("Delivery = %+v, want %+v", del, want)
	}
	// The caller logs the failure at ERROR, without the cause it does not know.
	got := logs.String()
	if !strings.Contains(got, "level=WARN") || !strings.Contains(got, "memberId=orders") || strings.Contains(got, "level=ERROR") {
		t.Errorf("want one WARN with the cause and no ERROR: %s", got)
	}
}

// Half of the work can be enough to act on. Only a callout of which nothing was
// sent may run again without harm.
func TestDeliver_StreamBrokenMidwayThroughTheWork(t *testing.T) {
	lis := startCnode(t, readyThenWait) // does not read, so the windows fill
	s := open(t, newClient(t, endpoint.Options{}), lis.url())
	defer s.Close()
	const part = 32 << 10
	opening := lis.received.Load()
	go func() {
		for end := time.Now().Add(patience); lis.received.Load() < opening+part && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		lis.conns.Range(func(_, conn any) bool { conn.(net.Conn).Close(); return true })
	}()
	want := internalgrpc.Delivery{Lost: true}
	if del := s.Deliver(within(t, 2*patience), event(strings.Repeat("x", 8<<20)), ""); del != want {
		t.Errorf("Delivery = %+v, want %+v", del, want)
	}
	if got := lis.received.Load() - opening; got < part || got > 4<<20 {
		t.Errorf("the compute node was sent %d bytes, want a part of the work", got)
	}
}

// Only the compute node's verdict proves that the connection works.
func TestDeliver_ConnectionIsKeptAfterAVerdict(t *testing.T) {
	tooLarge := eventFilling(t, calloutstream.MaxMessage+1, answerFrame)
	silence := func(s calloutServer) error { <-s.Context().Done(); return nil }
	for name, tc := range map[string]struct {
		serve func(lis *listener, s calloutServer) error
		bytes int
		leave bool // the caller leaves, rather than the time being up
		conns int32
	}{
		"answer":                {serve: func(_ *listener, s calloutServer) error { return echo(s) }, conns: 1},
		"not delivered":         {serve: func(_ *listener, s calloutServer) error { return send(notDelivered())(s) }, conns: 1},
		"application failed":    {serve: func(_ *listener, s calloutServer) error { return send(appFailed(cyodapb.AppFailed_STATUS, 500))(s) }, conns: 1},
		"answer over the limit": {serve: func(_ *listener, s calloutServer) error { return send(answerFrame(tooLarge))(s) }, conns: 1},
		"verdict before the whole work was taken": {serve: func(lis *listener, s calloutServer) error {
			before := lis.received.Load()
			if err := sendReady(s); err != nil {
				return err
			}
			for lis.received.Load() < before+32<<10 && s.Context().Err() == nil {
				time.Sleep(time.Millisecond)
			}
			if err := s.Send(appFailed(cyodapb.AppFailed_STATUS, 413)); err != nil {
				return err
			}
			return silence(s)
		}, bytes: 8 << 20, conns: 1},
		"no answer in time": {serve: func(_ *listener, s calloutServer) error { return afterWork(silence)(s) }, conns: 2},
		"caller left":       {serve: func(_ *listener, s calloutServer) error { return afterWork(silence)(s) }, leave: true, conns: 2},
		"work not taken":    {serve: func(_ *listener, s calloutServer) error { return readyThenWait(s) }, bytes: 8 << 20, conns: 2},
		"stream lost": {serve: func(_ *listener, s calloutServer) error {
			return afterWork(func(calloutServer) error { return nil })(s)
		}, conns: 2},
	} {
		t.Run(name, func(t *testing.T) {
			lis := listen(t, "127.0.0.1:0")
			serveCnode(t, lis, func(s calloutServer) error { return tc.serve(lis, s) }, grpc.MaxSendMsgSize(2*calloutstream.MaxMessage))
			c := newClient(t, endpoint.Options{})
			s := open(t, c, lis.url())
			limit := patience
			if tc.conns == 2 && !tc.leave {
				limit = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			if tc.leave {
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			s.Deliver(ctx, event(strings.Repeat("x", tc.bytes)), "")
			s.Close()
			open(t, c, lis.url()).Close()
			if got := lis.accepted.Load(); got != tc.conns {
				t.Errorf("%d connections, want %d", got, tc.conns)
			}
		})
	}
}

// A compute node can vanish without a word. The next try must not spend the
// callout's ready budget on the connection to it.
func TestOpen_AfterTheCnodeVanished(t *testing.T) {
	url, shut, _ := valve(t, startCnode(t, readyThenWait).Addr().String())
	c := newClient(t, endpoint.Options{})
	s := open(t, c, url)
	shut()
	s.Deliver(within(t, 200*time.Millisecond), event("work"), "")
	s.Close()
	next, err := c.Open(within(t, patience), at(url))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	next.Close()
}

func TestDeliver_CancelReachesTheCnode(t *testing.T) {
	taken, cancelled := make(chan struct{}), make(chan struct{})
	lis := startCnode(t, afterWork(func(s calloutServer) error {
		close(taken)
		<-s.Context().Done()
		close(cancelled)
		return nil
	}))
	s := open(t, newClient(t, endpoint.Options{}), lis.url())
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-taken; cancel() }()
	if del := s.Deliver(ctx, event("work"), ""); del != (internalgrpc.Delivery{}) {
		t.Errorf("Delivery = %+v, want none: the context ended first", del)
	}
	s.Close()
	await(t, cancelled)
}

// valve passes bytes between a client and a server. shut makes it take no more
// than the next 1 KiB from the client on the connections open by then, and drop
// it; later ones work. dropped reports that this much has come.
func valve(t *testing.T, target string) (url string, shut func(), dropped <-chan struct{}) {
	t.Helper()
	lis := listen(t, "127.0.0.1:0")
	var mu sync.Mutex
	current, full := make(chan struct{}), make(chan struct{}, 10)
	go func() {
		for {
			in, err := lis.Listener.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				return
			}
			t.Cleanup(func() { in.Close(); out.Close() })
			closed := func() chan struct{} {
				mu.Lock()
				defer mu.Unlock()
				return current
			}()
			go io.Copy(in, out)
			go func() {
				buf := make([]byte, 4<<10)
				for left := 1 << 10; left > 0; {
					n, err := in.Read(buf)
					if err != nil {
						out.Close()
						return
					}
					select {
					case <-closed:
						left -= n
					default:
						out.Write(buf[:n])
					}
				}
				full <- struct{}{}
			}()
		}
	}()
	return lis.url(), func() {
		mu.Lock()
		defer mu.Unlock()
		close(current)
		current = make(chan struct{})
	}, full
}

// A compute node that hangs must not hold the callout, whose transaction is
// open: Deliver ends with its context and Close at once.
func TestDeliver_HungCnodeDoesNotHoldTheCallout(t *testing.T) {
	const window = 32 << 20
	// More than the client takes in while nobody reads the callbacks.
	flood := func(s calloutServer) error {
		for range 200 {
			if err := s.Send(tunnel(make([]byte, 32<<10))); err != nil {
				return err
			}
		}
		<-s.Context().Done()
		return nil
	}
	for name, start := range map[string]func(*testing.T) (string, func()){
		"takes no work": func(t *testing.T) (string, func()) {
			return startCnode(t, readyThenWait).url(), func() {}
		},
		"takes no bytes": func(t *testing.T) (string, func()) {
			writing := make(chan (<-chan struct{}), 1)
			lis := startCnode(t, func(s calloutServer) error {
				if err := sendReady(s); err != nil {
					return err
				}
				select {
				case <-<-writing: // the work, as the client has nothing else to send that is as long
				case <-s.Context().Done():
					return nil
				}
				return flood(s)
			}, grpc.InitialWindowSize(window), grpc.InitialConnWindowSize(window))
			url, shut, dropped := valve(t, lis.Addr().String())
			writing <- dropped
			return url, shut
		},
		"sends more than is read": func(t *testing.T) (string, func()) {
			return startCnode(t, afterWork(flood)).url(), func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			url, shut := start(t)
			c := newClient(t, endpoint.Options{Callbacks: func(net.Conn, string) func() { return func() {} }})
			s := open(t, c, url)
			shut()
			begin := time.Now()
			del := s.Deliver(within(t, 2*time.Second), event(strings.Repeat("x", 12<<20)), "pass")
			s.Close()
			if took := time.Since(begin); took > patience/2 {
				t.Errorf("Deliver and Close took %v", took)
			}
			if del != (internalgrpc.Delivery{}) {
				t.Errorf("Delivery = %+v, want none: the context ended first", del)
			}
		})
	}
}

// serveHTTP is a Callbacks that serves h on the connection.
func serveHTTP(h http.Handler) func(net.Conn, string) func() {
	return func(conn net.Conn, _ string) func() {
		var h2c http.Protocols
		h2c.SetUnencryptedHTTP2(true)
		srv := &http.Server{Handler: h, Protocols: &h2c}
		one := make(chan net.Conn, 1)
		one <- conn
		go srv.Serve(chanListener(one))
		return func() { conn.Close(); srv.Close() }
	}
}

type chanListener chan net.Conn

func (l chanListener) Accept() (net.Conn, error) {
	c, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l chanListener) Close() error   { close(l); return nil }
func (l chanListener) Addr() net.Addr { return &net.TCPAddr{} }

// callbackClient opens the compute node's end of the callback connection.
func callbackClient(s calloutServer) (*http.ClientConn, error) {
	conn := calloutstream.New(func(p []byte) error { return s.Send(tunnel(p)) })
	go func() {
		defer conn.Close()
		for {
			f, err := s.Recv()
			if err != nil || conn.Feed(f.GetTunnel()) != nil {
				return
			}
		}
	}()
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: &h2c, DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil }}
	return tr.NewClientConn(s.Context(), "http", "cyoda:80")
}

// callback posts body to cyoda and returns the answer.
func callback(cc *http.ClientConn, body string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, "http://cyoda/", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	resp, err := cc.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func TestDeliver_CallbackServedOnTheStream(t *testing.T) {
	large := strings.Repeat("y", 3<<20)
	lis := startCnode(t, afterWork(func(s calloutServer) error {
		cc, err := callbackClient(s)
		if err != nil {
			return err
		}
		got, err := callback(cc, large)
		if err != nil {
			return err
		}
		if got != large {
			got = "a changed body"
		} else {
			got = "served"
		}
		return sendAnswer(s, got)
	}))
	var stopped atomic.Bool
	c := newClient(t, endpoint.Options{Callbacks: func(conn net.Conn, pass string) func() {
		if pass != "the-pass" {
			t.Errorf("pass = %q", pass)
		}
		stop := serveHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) }))(conn, pass)
		return func() { stopped.Store(true); stop() }
	}})
	s := open(t, c, lis.url())
	defer s.Close()
	del := s.Deliver(within(t, patience), event("work"), "the-pass")
	if del.Answer.GetTextData() != "served" || !del.SawCallback {
		t.Errorf("Delivery = %+v, want the answer and SawCallback", del)
	}
	if !stopped.Load() {
		t.Error("the callbacks were not stopped with the try")
	}
}

// openingStream reports when the callback connection on it has been opened: the
// compute node has sent all that it sends without a request, the last of which
// acknowledges cyoda's settings.
type openingStream struct {
	calloutServer
	mu     sync.Mutex
	sent   []byte
	opened chan struct{}
}

func (s *openingStream) Send(f *cyodapb.CalloutFrame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	const settingsAck = "\x00\x00\x00\x04\x01\x00\x00\x00\x00"
	was := bytes.Contains(s.sent, []byte(settingsAck))
	if err := s.calloutServer.Send(f); err != nil {
		return err
	}
	s.sent = append(s.sent, f.GetTunnel()...)
	if !was && bytes.Contains(s.sent, []byte(settingsAck)) {
		close(s.opened)
	}
	return nil
}

// SawCallback proves that the application had the work, so the opening of the
// callback connection alone, which the compute node does for every callout with
// a pass, must not set it.
func TestDeliver_SawCallbackOnlyAfterARequest(t *testing.T) {
	for name, tc := range map[string]struct {
		call bool
		end  func(calloutServer) error
		want internalgrpc.Delivery
	}{
		"no callback, not delivered": {false, func(s calloutServer) error { return s.Send(notDelivered()) },
			internalgrpc.Delivery{NotDelivered: true}},
		"callback, not delivered": {true, func(s calloutServer) error { return s.Send(notDelivered()) },
			internalgrpc.Delivery{NotDelivered: true, SawCallback: true}},
		"callback, lost": {true, func(calloutServer) error { return nil },
			internalgrpc.Delivery{Lost: true, SawCallback: true}},
		"callback, no answer": {true, nil, // the caller leaves
			internalgrpc.Delivery{SawCallback: true}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithTimeout(t.Context(), patience)
			defer leave()
			lis := startCnode(t, afterWork(func(s calloutServer) error {
				opening := &openingStream{calloutServer: s, opened: make(chan struct{})}
				cc, err := callbackClient(opening)
				if err != nil {
					return err
				}
				if tc.call {
					if _, err := callback(cc, "x"); err != nil {
						return err
					}
				} else {
					// What follows on the stream arrives after the opening.
					select {
					case <-opening.opened:
					case <-s.Context().Done():
						return nil
					}
				}
				if tc.end == nil {
					leave()
					<-s.Context().Done()
					return nil
				}
				return tc.end(s)
			}))
			c := newClient(t, endpoint.Options{Callbacks: serveHTTP(http.NotFoundHandler())})
			s := open(t, c, lis.url())
			defer s.Close()
			if del := s.Deliver(ctx, event("work"), "pass"); del != tc.want {
				t.Errorf("Delivery = %+v, want %+v", del, tc.want)
			}
		})
	}
}

// Callbacks that ended, by stop or by the other end's fault, are not a verdict.
func TestDeliver_AnswerAfterTheCallbacksEnded(t *testing.T) {
	lis := startCnode(t, afterWork(func(s calloutServer) error {
		for range 100 {
			if err := s.Send(tunnel(make([]byte, 32<<10))); err != nil { // not HTTP/2
				return err
			}
		}
		return sendAnswer(s, "done")
	}))
	c := newClient(t, endpoint.Options{Callbacks: func(conn net.Conn, _ string) func() { conn.Close(); return func() {} }})
	s := open(t, c, lis.url())
	defer s.Close()
	if del := s.Deliver(within(t, patience), event("work"), "pass"); del.Answer.GetTextData() != "done" {
		t.Errorf("Delivery = %+v, want the answer", del)
	}
}

func TestDeliver_ClientClosedAfterTheWork(t *testing.T) {
	c := newClient(t, endpoint.Options{})
	lis := startCnode(t, afterWork(func(s calloutServer) error { _ = c.Close(); <-s.Context().Done(); return nil }))
	logs := captureLogs(t)
	s := open(t, c, lis.url())
	defer s.Close()
	want := internalgrpc.Delivery{Lost: true, Closed: true}
	if del := s.Deliver(within(t, patience), event("work"), ""); del != want {
		t.Errorf("Delivery = %+v, want %+v", del, want)
	}
	if got := logs.String(); strings.Contains(got, "level=WARN") || strings.Contains(got, "level=ERROR") {
		t.Errorf("logged as a failure: %s", got)
	}
}
