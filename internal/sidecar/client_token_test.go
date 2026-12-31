package sidecar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

const testSecret = "s3cr:et/+"

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return u
}

// tokenEndpoint starts a cyoda whose token endpoint is h and returns the
// client's token source.
func tokenEndpoint(t *testing.T, h http.HandlerFunc) *ClientToken {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewClientToken(mustURL(t, srv.URL+"/api/"), testTenant, "client a", testSecret)
}

func issue(w http.ResponseWriter, token string, expiresIn int) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":%d}`, token, expiresIn)
}

func TestClientToken_Request(t *testing.T) {
	c := tokenEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.RequestURI != "/api/tenants/tenant-a/oauth/token" {
			t.Errorf("request = %s %s", r.Method, r.RequestURI)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" || string(body) != "grant_type=client_credentials" {
			t.Errorf("body = %s %q", ct, body)
		}
		// RFC 6749 2.3.1: each part is form-encoded within the header.
		if id, secret, _ := r.BasicAuth(); id != "client+a" || secret != "s3cr%3Aet%2F%2B" {
			t.Errorf("credentials = %q, %q", id, secret)
		}
		issue(w, "tok", 3600)
	})
	for range 3 {
		if got, err := c.Bearer(t.Context()); got != "tok" || err != nil {
			t.Fatalf("Bearer = %q, %v", got, err)
		}
	}
}

// answers is a transport that answers every request with h.
type answers http.HandlerFunc

func (h answers) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, r)
	return w.Result(), nil
}

func TestClientToken_RenewedBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		issued := 0
		c := NewClientToken(mustURL(t, "http://cyoda.example"), testTenant, "c", testSecret)
		c.transport = answers(func(w http.ResponseWriter, _ *http.Request) {
			issued++
			issue(w, fmt.Sprintf("tok-%d", issued), 100)
		})
		for _, step := range []struct {
			after time.Duration
			want  string
		}{{0, "tok-1"}, {79 * time.Second, "tok-1"}, {2 * time.Second, "tok-2"}, {79 * time.Second, "tok-2"}} {
			time.Sleep(step.after)
			if got, err := c.Bearer(t.Context()); got != step.want || err != nil {
				t.Errorf("Bearer = %q, %v; want %q", got, err, step.want)
			}
		}
	})
}

// The monotonic clock can stand still while the machine is suspended, and the
// token expires all the same.
func TestClientToken_ExpiresWhileSuspended(t *testing.T) {
	issued := 0
	c := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		issued++
		issue(w, fmt.Sprintf("tok-%d", issued), 3600)
	})
	if got, err := c.Bearer(t.Context()); got != "tok-1" || err != nil {
		t.Fatalf("Bearer = %q, %v", got, err)
	}
	func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		wallBack(&c.asked, time.Hour)
	}()
	if got, err := c.Bearer(t.Context()); got != "tok-2" || err != nil {
		t.Errorf("Bearer after an hour of suspension = %q, %v; want tok-2", got, err)
	}
}

// wallBack moves the wall clock reading of a t from time.Now back by d and leaves
// the monotonic one: d has passed since for the first clock only. Package time
// offers no way to do this; the seconds are at bit 30 of the first word.
func wallBack(t *time.Time, d time.Duration) {
	*(*uint64)(unsafe.Pointer(t)) -= uint64(d/time.Second) << 30
}

// Callers that come together get the token of one request, and one that leaves
// takes nothing from the others.
func TestClientToken_OneRequestForConcurrentCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		c := NewClientToken(mustURL(t, "http://cyoda.example"), testTenant, "c", testSecret)
		c.transport = answers(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			time.Sleep(time.Second)
			if err := r.Context().Err(); err != nil {
				t.Errorf("the request was given up: %v", err)
			}
			issue(w, "tok", 3600)
		})

		first, leave := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, err := c.Bearer(first)
			left <- err
		}()
		synctest.Wait()
		for range 10 {
			go func() {
				if got, err := c.Bearer(t.Context()); got != "tok" || err != nil {
					t.Errorf("Bearer = %q, %v", got, err)
				}
			}()
		}
		synctest.Wait()
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Errorf("the caller that left got %v", err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if n := requests.Load(); n != 1 {
			t.Errorf("%d requests, want 1", n)
		}
	})
}

func TestClientToken_Forget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		c := NewClientToken(mustURL(t, "http://cyoda.example"), testTenant, "c", testSecret)
		c.transport = answers(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(time.Second)
			issue(w, fmt.Sprintf("tok-%d", requests.Add(1)), 3600)
		})
		if got, err := c.Bearer(t.Context()); got != "tok-1" || err != nil {
			t.Fatalf("Bearer = %q, %v", got, err)
		}
		// Many callers are told at once that tok-1 is refused.
		for range 10 {
			go func() {
				c.Forget("tok-1")
				if got, err := c.Bearer(t.Context()); got != "tok-2" || err != nil {
					t.Errorf("Bearer = %q, %v; want tok-2", got, err)
				}
			}()
		}
		time.Sleep(2 * time.Second)
		c.Forget("tok-1") // one that comes late
		if got, err := c.Bearer(t.Context()); got != "tok-2" || err != nil {
			t.Errorf("Bearer = %q, %v; want tok-2", got, err)
		}
		if n := requests.Load(); n != 2 {
			t.Errorf("%d requests, want 2", n)
		}
	})
}

// The failure is the caller's to log.
func TestClientToken_BrokenAnswerNotLogged(t *testing.T) {
	log := captureLog(t)
	c := tokenEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "{")
	})
	if _, err := c.Bearer(t.Context()); err == nil {
		t.Error("a broken answer gave a token")
	}
	if log.String() != "" {
		t.Errorf("log = %q, want nothing", log)
	}
}

func TestClientToken_Failure(t *testing.T) {
	respond := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
	}
	for _, tc := range []struct {
		name    string
		h       http.HandlerFunc
		refused bool
	}{
		{"wrong secret", respond(401, `{"error":"invalid_client leaked"}`), true},
		{"redirect", respond(307, "leaked"), true},
		{"not a token", respond(200, "leaked"), true},
		{"no token", respond(200, `{"expires_in":10,"leaked":1}`), true},
		{"no life", respond(200, `{"access_token":"leaked","expires_in":0}`), true},
		{"busy", respond(503, "leaked"), false},
		{"too many requests", respond(429, "leaked"), false},
		{"lost", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			c := tokenEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				tc.h(w, r)
			})
			for range 2 { // a failure is not kept
				token, err := c.Bearer(t.Context())
				if err == nil || token != "" {
					t.Fatalf("Bearer = %q, %v; want an error", token, err)
				}
				if errors.Is(err, errTokenRefused) != tc.refused {
					t.Errorf("error = %v; says refused: %v, want %v", err, !tc.refused, tc.refused)
				}
				if s := err.Error(); strings.Contains(s, "leaked") || strings.Contains(s, "s3cr") {
					t.Errorf("the error repeats what it must not: %v", err)
				}
			}
			if n := requests.Load(); n != 2 {
				t.Errorf("%d requests, want 2", n)
			}
		})
	}
}
