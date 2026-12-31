package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

const (
	requestBody = "{\"requestId\": \"r-1\",\n  \"name\":\"Zoë\"}"
	answerBody  = "{ \"requestId\":\"r-1\",\n \"success\": true, \"note\":\"Zoë\" }\n"
)

func stringAttr(s string) *cepb.CloudEvent_CloudEventAttributeValue {
	return &cepb.CloudEvent_CloudEventAttributeValue{Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeString{CeString: s}}
}

// callout returns the event of a processor callout. It carries pass if pass is
// not empty.
func callout(pass string) *cepb.CloudEvent {
	ce := &cepb.CloudEvent{
		Id:          "e-1",
		Source:      "cyoda",
		SpecVersion: "1.0",
		Type:        internalgrpc.EntityProcessorCalculationRequest,
		Attributes: map[string]*cepb.CloudEvent_CloudEventAttributeValue{
			"time": {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeTimestamp{
				CeTimestamp: timestamppb.New(time.Date(2026, 5, 4, 3, 2, 1, 120_000_000, time.UTC)),
			}},
			"authtype":     stringAttr("user"),
			"authid":       stringAttr("Zoë"),
			"authexectype": stringAttr("service"),
			"authexecid":   stringAttr(`50% "a b"`),
			"authclaims":   stringAttr("ROLE_M2M,ROLE_ADMIN"),
		},
		Data: &cepb.CloudEvent_TextData{TextData: requestBody},
	}
	internalgrpc.AttachTxToken(ce, pass)
	return ce
}

// application starts an application served by h.
func application(t *testing.T, h http.HandlerFunc) *Application {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return newApplication(t, srv.URL+"/callouts?v=1")
}

func newApplication(t *testing.T, url string) *Application {
	t.Helper()
	app, err := NewApplication(url)
	if err != nil {
		t.Fatalf("application: %v", err)
	}
	return app
}

// refusedApplication is an application whose port nobody listens on.
func refusedApplication(t *testing.T) *Application {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	lis.Close()
	return newApplication(t, "http://"+lis.Addr().String())
}

func answerJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, body)
}

// logBuffer holds log text and may be read while others write.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog collects what is logged during the test.
func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

func TestApp_RequestHeaders(t *testing.T) {
	var got *http.Request
	var body []byte
	app := application(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		answerJSON(w, answerBody)
	})

	ce := callout("the-pass")
	ce.Attributes["datacontenttype"] = stringAttr("application/json")
	app.Post(t.Context(), ce)

	if got == nil {
		t.Fatal("nothing was posted")
	}
	if got.Method != http.MethodPost || got.RequestURI != "/callouts?v=1" {
		t.Errorf("request = %s %s, want POST /callouts?v=1", got.Method, got.RequestURI)
	}
	if string(body) != requestBody {
		t.Errorf("body = %q, want %q", body, requestBody)
	}
	for name, want := range map[string]string{
		"Content-Type":    "application/json",
		"ce-id":           "e-1",
		"ce-type":         "EntityProcessorCalculationRequest",
		"ce-source":       "cyoda",
		"ce-specversion":  "1.0",
		"ce-time":         "2026-05-04T03:02:01.12Z",
		"ce-cyodatxtoken": "the-pass",
		"ce-authtype":     "user",
		"ce-authid":       "Zo%C3%AB",
		"ce-authexectype": "service",
		"ce-authexecid":   "50%25%20%22a%20b%22",
		"ce-authclaims":   "ROLE_M2M,ROLE_ADMIN",
	} {
		if v := got.Header.Values(name); len(v) != 1 || v[0] != want {
			t.Errorf("%s = %q, want %q", name, v, want)
		}
	}
	// The binding gives this attribute as Content-Type only.
	if v := got.Header.Values("ce-datacontenttype"); v != nil {
		t.Errorf("ce-datacontenttype = %q, want none", v)
	}
	// The answer is passed on as it is, so none may be compressed for the
	// sidecar's sake.
	if v := got.Header.Get("Accept-Encoding"); v != "" {
		t.Errorf("Accept-Encoding = %q, want none", v)
	}
}

// A callout without data is posted with an empty body of known length, not as a
// chunked one, which not every server takes.
func TestApp_NoData(t *testing.T) {
	var got *http.Request
	app := application(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		answerJSON(w, answerBody)
	})
	ce := callout("")
	ce.Data = nil
	if f := app.Post(t.Context(), ce); f.GetAnswer() == nil {
		t.Fatalf("frame = %v, want an answer", f)
	}
	if got.ContentLength != 0 || got.Header.Get("Content-Length") != "0" || len(got.TransferEncoding) != 0 {
		t.Errorf("Content-Length %q, Transfer-Encoding %v; want 0 and none", got.Header.Get("Content-Length"), got.TransferEncoding)
	}
}

func TestNewApplication_Refuses(t *testing.T) {
	for _, url := range []string{
		"",
		"127.0.0.1:8080",
		"/callouts",
		"ftp://127.0.0.1",
		"http://",
		"http://:8080",
		"http://127.0.0.1:port",
		"http://127.0.0.1:0",
		"http://127.0.0.1:65536",
		"http://user:s3cret@127.0.0.1",
		"http://user:s3cret/@127.0.0.1",
	} {
		_, err := NewApplication(url)
		if err == nil {
			t.Errorf("NewApplication(%q) accepted the URL", url)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("the error repeats the password: %v", err)
		}
	}
}

func TestAttributeText(t *testing.T) {
	at := timestamppb.New(time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC))
	for want, v := range map[string]*cepb.CloudEvent_CloudEventAttributeValue{
		"text":                 stringAttr("text"),
		"true":                 {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeBoolean{CeBoolean: true}},
		"-7":                   {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeInteger{CeInteger: -7}},
		"AP8=":                 {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeBytes{CeBytes: []byte{0, 255}}},
		"https://a.example/b":  {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeUri{CeUri: "https://a.example/b"}},
		"/b":                   {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeUriRef{CeUriRef: "/b"}},
		"2026-05-04T03:02:01Z": {Attr: &cepb.CloudEvent_CloudEventAttributeValue_CeTimestamp{CeTimestamp: at}},
	} {
		if got := attributeText(v); got != want {
			t.Errorf("attributeText(%v) = %q, want %q", v, got, want)
		}
	}
}

func appFailed(reason cyodapb.AppFailed_Reason, status int32) *cyodapb.CalloutFrame {
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_AppFailed{AppFailed: &cyodapb.AppFailed{Reason: reason, Status: status}}}
}

func TestApp_Outcomes(t *testing.T) {
	respond := func(status int, contentType, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
	}
	redirects := 0
	for _, tc := range []struct {
		name string
		h    http.HandlerFunc
		want *cyodapb.CalloutFrame
	}{
		{"HTML", respond(200, "text/html", "<p>hello</p>"), appFailed(cyodapb.AppFailed_NOT_JSON, 0)},
		{"JSON named as text", respond(200, "text/plain", answerBody), appFailed(cyodapb.AppFailed_NOT_JSON, 0)},
		{"text named as JSON", respond(200, "application/json", "hello"), appFailed(cyodapb.AppFailed_NOT_JSON, 0)},
		{"JSON that is not UTF-8", respond(200, "application/json", "{\"a\":\"\xff\"}"), appFailed(cyodapb.AppFailed_NOT_JSON, 0)},
		{"no body", respond(200, "application/json", ""), appFailed(cyodapb.AppFailed_NOT_JSON, 0)},
		{"201", respond(201, "application/json", answerBody), appFailed(cyodapb.AppFailed_STATUS, 201)},
		{"204", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }, appFailed(cyodapb.AppFailed_STATUS, 204)},
		{"404", respond(404, "application/json", answerBody), appFailed(cyodapb.AppFailed_STATUS, 404)},
		{"500", respond(500, "application/json", answerBody), appFailed(cyodapb.AppFailed_STATUS, 500)},
		{"307 is not followed", func(w http.ResponseWriter, r *http.Request) {
			redirects++
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(307)
		}, appFailed(cyodapb.AppFailed_STATUS, 307)},
		{"over 16 MiB", respond(200, "application/json", `"`+strings.Repeat("a", 16<<20)+`"`), appFailed(cyodapb.AppFailed_TOO_LARGE, 0)},
		{"16 MiB, too large with its envelope", respond(200, "application/json", `"`+strings.Repeat("a", 16<<20-2)+`"`), appFailed(cyodapb.AppFailed_TOO_LARGE, 0)},
		{"closed after the request", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		}, appFailed(cyodapb.AppFailed_CONNECTION_LOST, 0)},
		{"closed within the answer", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			answerJSON(w, `{"requestId"`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}, appFailed(cyodapb.AppFailed_CONNECTION_LOST, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := captureLog(t)
			app := application(t, tc.h)
			got := app.Post(t.Context(), callout("the-pass"))
			if !proto.Equal(got, tc.want) {
				t.Errorf("frame = %.200v, want %v", got, tc.want)
			}
			if !strings.Contains(log.String(), "level=ERROR") || strings.Contains(log.String(), "the-pass") {
				t.Errorf("log = %q, want an ERROR line without the pass", log)
			}
			select {
			case <-app.Refused():
				t.Error("the application counts as refusing connections")
			default:
			}
		})
	}
	if redirects != 1 {
		t.Errorf("the redirecting application was called %d times, want 1", redirects)
	}

	t.Run("refused connection", func(t *testing.T) {
		log := captureLog(t)
		app := refusedApplication(t)
		for range 2 {
			if got := app.Post(t.Context(), callout("the-pass")); got.GetNotDelivered() == nil {
				t.Errorf("frame = %v, want not_delivered", got)
			}
		}
		if !strings.Contains(log.String(), "level=ERROR") || strings.Contains(log.String(), "the-pass") {
			t.Errorf("log = %q, want an ERROR line without the pass", log)
		}
		select {
		case <-app.Refused():
		default:
			t.Error("Refused does not say that the connection was refused")
		}
	})
}

// An application that cannot be reached must not use up the time that another
// try needs, and has not seen the callout.
func TestApp_ConnectingHasALimit(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0") // takes connections and never says a word
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = silent.Close() })
	for name, address := range map[string]string{
		"a host that drops packets": "http://192.0.2.1", // reserved, belongs to nobody
		"no TLS handshake":          "https://" + silent.Addr().String(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app, err := NewApplication(address)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if got := app.Post(ctx, callout("")); got.GetNotDelivered() == nil || ctx.Err() != nil {
				t.Errorf("frame = %v, %v, want not_delivered before the callout's time is up", got, ctx.Err())
			}
		})
	}
}

func TestApp_Answer(t *testing.T) {
	for request, response := range map[string]string{
		"EntityProcessorCalculationRequest": "EntityProcessorCalculationResponse",
		"EntityCriteriaCalculationRequest":  "EntityCriteriaCalculationResponse",
		"EntityFunctionCalculationRequest":  "EntityFunctionCalculationResponse",
	} {
		t.Run(request, func(t *testing.T) {
			app := application(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				io.WriteString(w, answerBody)
			})
			ce := callout("")
			ce.Type = request
			got := app.Post(t.Context(), ce).GetAnswer()
			if got == nil {
				t.Fatal("no answer")
			}
			if got.Type != response || got.Id == "" || got.Source == "" || got.SpecVersion != "1.0" {
				t.Errorf("answer = %v, want a complete event of type %s", got, response)
			}
			if got.GetTextData() != answerBody {
				t.Errorf("body = %q, want %q", got.GetTextData(), answerBody)
			}
		})
	}

	t.Run("nearly 16 MiB", func(t *testing.T) {
		body := `"` + strings.Repeat("a", 16<<20-1024) + `"`
		app := application(t, func(w http.ResponseWriter, _ *http.Request) { answerJSON(w, body) })
		got := app.Post(t.Context(), callout(""))
		if got.GetAnswer().GetTextData() != body {
			t.Fatalf("frame = %.200v, want the answer", got)
		}
		if size := proto.Size(got); size > calloutstream.MaxMessage {
			t.Errorf("the frame has %d bytes, more than a message may have", size)
		}
	})
}

// A caller that gives up is not a failure of the application.
func TestApp_GivenUp(t *testing.T) {
	log := captureLog(t)
	ctx, cancel := context.WithCancel(t.Context())
	app := application(t, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
	})
	app.Post(ctx, callout(""))
	if log.String() != "" {
		t.Errorf("log = %q, want nothing", log)
	}
}

func TestApp_NoReuseOfClosedConnection(t *testing.T) {
	// The connection is closed after each answer, and the answer does not say so.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { lis.Close() })
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			go answerAndClose(c)
		}
	}()

	app := newApplication(t, "http://"+lis.Addr().String())
	for i := range 50 {
		if got := app.Post(t.Context(), callout("")); got.GetAnswer() == nil {
			t.Fatalf("post %d = %v, want an answer", i, got)
		}
	}
}

// An application that offers HTTP/2 gets every callout by HTTP/1.1, on a
// connection opened for it, also after a try given up while connecting.
func TestApp_NewConnectionOverTLS(t *testing.T) {
	var mu sync.Mutex
	opened := map[string]bool{} // by the address of the client's end
	var got []*http.Request
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		func() {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, r)
		}()
		answerJSON(w, answerBody)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			mu.Lock()
			defer mu.Unlock()
			opened[c.RemoteAddr().String()] = true
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	app := newApplication(t, srv.URL)
	// A transport that is given a TLS configuration before its first use leaves
	// HTTP/2 out for that reason alone. This call settles its protocols first.
	app.transport.CloseIdleConnections()
	if app.transport.TLSClientConfig == nil {
		app.transport.TLSClientConfig = &tls.Config{}
	}
	app.transport.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs

	for i := range 10 {
		ctx, cancel := context.WithCancel(t.Context())
		app.Post(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			TLSHandshakeDone: func(tls.ConnectionState, error) { cancel() },
		}), callout(""))
		cancel()

		before := func() map[string]bool {
			mu.Lock()
			defer mu.Unlock()
			got = nil
			return maps.Clone(opened)
		}()
		if f := app.Post(t.Context(), callout("")); f.GetAnswer() == nil {
			t.Fatalf("post %d = %v, want an answer", i, f)
		}
		r := func() *http.Request {
			mu.Lock()
			defer mu.Unlock()
			return got[len(got)-1]
		}()
		if r.Proto != "HTTP/1.1" {
			t.Errorf("post %d came by %s, want HTTP/1.1", i, r.Proto)
		}
		if before[r.RemoteAddr] {
			t.Errorf("post %d came on a connection opened before it", i)
		}
	}
}

func answerAndClose(c net.Conn) {
	defer c.Close()
	r, err := http.ReadRequest(bufio.NewReader(c))
	if err != nil {
		return
	}
	io.Copy(io.Discard, r.Body)
	fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(answerBody), answerBody)
}
