package endpoint_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/cyoda/cyoda-go/internal/callout/endpoint"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// idToken returns a token that expires after left. n tells tokens apart.
func idToken(left time.Duration, n int32) string {
	seg := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return seg(`{"alg":"RS256"}`) + "." + seg(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(left).Unix())) + "." + seg(fmt.Sprint("signature ", n))
}

func atGoogle(url string) *internalgrpc.Endpoint {
	ep := at(url)
	ep.Login = endpoint.LoginGoogle
	return ep
}

func googleClient(t *testing.T, metadataServer http.HandlerFunc) *endpoint.Client {
	t.Helper()
	srv := httptest.NewServer(metadataServer)
	t.Cleanup(srv.Close)
	c := newClient(t, endpoint.Options{})
	c.UseMetadataServer(srv.URL)
	return c
}

func TestGoogleLogin_SendsAnIDTokenForTheURL(t *testing.T) {
	seen := make(chan metadata.MD, 1)
	lis := startCnode(t, func(s calloutServer) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		seen <- md
		return readyThenWait(s)
	})
	token := idToken(time.Hour, 1)
	c := googleClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Metadata-Flavor"); got != "Google" {
			t.Errorf("Metadata-Flavor = %q, want Google", got)
		}
		if want := "/computeMetadata/v1/instance/service-accounts/default/identity"; r.URL.Path != want {
			t.Errorf("path = %q, want %q", r.URL.Path, want)
		}
		if got := r.URL.Query().Get("audience"); got != lis.url() {
			t.Errorf("audience = %q, want %q", got, lis.url())
		}
		fmt.Fprintln(w, token)
	})
	s, err := c.Open(within(t, patience), atGoogle(lis.url()))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s.Close()
	if got := await(t, seen).Get("x-serverless-authorization"); len(got) != 1 || got[0] != "Bearer "+token {
		t.Errorf("x-serverless-authorization = %q, want the token once", got)
	}
}

func TestGoogleLogin_CachedUntilShortlyBeforeExpiry(t *testing.T) {
	for name, tc := range map[string]struct {
		left time.Duration
		want int32
	}{
		"long left":  {6 * time.Minute, 2},
		"short left": {4 * time.Minute, 4},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32
			c := googleClient(t, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, idToken(tc.left, asked.Add(1)))
			})
			// A token is for one URL, so two endpoints need two.
			for _, lis := range []*listener{startCnode(t, readyThenWait), startCnode(t, readyThenWait)} {
				for range 2 {
					s, err := c.Open(within(t, patience), atGoogle(lis.url()))
					if err != nil {
						t.Fatalf("Open: %v", err)
					}
					s.Close()
				}
			}
			if got := asked.Load(); got != tc.want {
				t.Errorf("the metadata server was asked %d times, want %d", got, tc.want)
			}
		})
	}
}

// The wall clock can be set back, and the token expires all the same.
func TestGoogleLogin_ExpiresWhenTheClockIsSetBack(t *testing.T) {
	var asked atomic.Int32
	c := googleClient(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, idToken(time.Hour, asked.Add(1)))
	})
	lis := startCnode(t, readyThenWait)
	for range 2 {
		s, err := c.Open(within(t, patience), atGoogle(lis.url()))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		s.Close()
		c.WallClockSetBack(time.Hour)
	}
	if got := asked.Load(); got != 2 {
		t.Errorf("the metadata server was asked %d times, want 2", got)
	}
}

func TestGoogleLogin_FailureIsAnOpenError(t *testing.T) {
	for name, tc := range map[string]struct {
		serve http.HandlerFunc
		want  string
	}{
		"refused":     {http.NotFound, "404"},
		"redirect":    {http.RedirectHandler("http://127.0.0.1:1/", http.StatusFound).ServeHTTP, "302"},
		"not a token": {func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<secret-page>") }, "not a token"},
		"no expiry": {func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "e30.e30.c2VjcmV0")
		}, "not a token"},
		"cut off": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, idToken(time.Hour, 1))
		}, "EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			lis := startCnode(t, readyThenWait)
			logs := captureLogs(t)
			s, err := googleClient(t, tc.serve).Open(within(t, patience), atGoogle(lis.url()))
			if err == nil {
				s.Close()
				t.Fatal("Open succeeded")
			}
			if !strings.Contains(err.Error(), "Google ID token") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to name the Google ID token and %q", err, tc.want)
			}
			for _, secret := range []string{"<secret-page>", "c2VjcmV0"} {
				if strings.Contains(logs.String()+err.Error(), secret) {
					t.Errorf("shows what the server sent: %s %v", logs, err)
				}
			}
			if got := lis.accepted.Load(); got != 0 {
				t.Errorf("%d connections to the endpoint, want none", got)
			}
		})
	}
}

func TestGoogleLogin_SilentMetadataServer(t *testing.T) {
	release := make(chan struct{})
	c := googleClient(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	ctx := within(t, 200*time.Millisecond)
	if s, err := c.Open(ctx, atGoogle("http://127.0.0.1:1")); err == nil {
		s.Close()
		t.Fatal("Open succeeded")
	}
	if ctx.Err() == nil {
		t.Error("Open returned before its context ended")
	}
}

func TestGoogleLogin_TokenIsNotLogged(t *testing.T) {
	token := idToken(time.Hour, 1)
	lis := startCnode(t, func(calloutServer) error { return status.Error(codes.PermissionDenied, "refused "+token) })
	logs := captureLogs(t)
	c := googleClient(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, token) })
	if s, err := c.Open(within(t, patience), atGoogle(lis.url())); err == nil {
		s.Close()
		t.Fatal("Open succeeded")
	} else if strings.Contains(logs.String()+err.Error(), token) {
		t.Errorf("the token is shown: %s %v", logs, err)
	}
}
