package dispatch

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/internal/platformclock"
)

// unusedAuth fails the test when a request gets as far as its envelope.
type unusedAuth struct {
	PeerAuth
	t *testing.T
}

func (a unusedAuth) Verify(*http.Request) ([]byte, PeerIdentity, ResponseBinding, error) {
	a.t.Error("the envelope was read")
	return nil, PeerIdentity{}, ResponseBinding{}, io.EOF
}

type unreadBody struct {
	io.ReadCloser
	t *testing.T
}

func (b unreadBody) Read(p []byte) (int, error) {
	b.t.Error("the body was read")
	return b.ReadCloser.Read(p)
}

// One HTTP/2 connection carries many requests, and each would have its body read
// before the envelope says who sent it.
func TestPeerRoutes_RefuseHTTP2(t *testing.T) {
	auth := unusedAuth{t: t}
	mux := http.NewServeMux()
	NewDispatchHandler(nil, auth).Register(mux)
	NewClockHandler(auth, nil).Register(mux)
	NewStatusHandler(auth, nil).Register(mux)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = unreadBody{r.Body, t}
		mux.ServeHTTP(w, r)
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: &http.Transport{Protocols: srv.Config.Protocols}, Timeout: time.Minute}
	t.Cleanup(client.CloseIdleConnections)

	for _, path := range []string{"/internal/dispatch/callout", ClockPath, StatusPath} {
		var log strings.Builder
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		body, end := io.Pipe() // never ends by itself
		resp, err := client.Post(srv.URL+path, "application/octet-stream", body)
		slog.SetDefault(prev)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		text, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = end.Close()
		if resp.StatusCode != http.StatusHTTPVersionNotSupported || !strings.Contains(string(text), "HTTP/1.1") {
			t.Errorf("%s: %d %q, want 505 and a text that names HTTP/1.1", path, resp.StatusCode, text)
		}
		if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || !strings.Contains(got, path) {
			t.Errorf("%s: logged %q, want one WARN line that names the route", path, got)
		}
	}
}

// A peer's port may offer HTTP/2, over TLS by negotiation.
func TestHTTPForwarder_SpeaksHTTP1(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			mux := http.NewServeMux()
			NewClockHandler(newAEAD(t), platformclock.NewHolder(platformclock.NewTest("peer", nil))).Register(mux)
			var proto string
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proto = r.Proto
				mux.ServeHTTP(w, r)
			}))
			f := clockSender(t)
			transport := f.client.Transport.(*http.Transport)
			if scheme == "https" {
				srv.EnableHTTP2 = true
				srv.StartTLS()
				transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				transport.TLSClientConfig.NextProtos = nil // the forwarder's to choose
			} else {
				srv.Config.Protocols = new(http.Protocols)
				srv.Config.Protocols.SetHTTP1(true)
				srv.Config.Protocols.SetUnencryptedHTTP2(true)
				srv.Start()
			}
			t.Cleanup(srv.Close)
			if _, err := f.PushClock(t.Context(), testSelfNodeID, srv.URL, clockSetting(5)); err != nil {
				t.Errorf("push: %v", err)
			}
			if proto != "HTTP/1.1" {
				t.Errorf("the forwarder spoke %q, want HTTP/1.1", proto)
			}
		})
	}
}
