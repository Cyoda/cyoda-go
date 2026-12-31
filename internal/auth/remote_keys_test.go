package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// jwksServer is a key server without a network, so that the tests run on
// synctest's clock. It reads its state when a request arrives and answers
// after delay.
type jwksServer struct {
	mu     sync.Mutex
	status int
	body   string
	delay  time.Duration
	err    error
	reads  int
}

func (s *jwksServer) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body, delay, err := func() (int, string, time.Duration, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reads++
		return s.status, s.body, s.delay, s.err
	}()
	select {
	case <-time.After(delay):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: status, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

func (s *jwksServer) set(change func(*jwksServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

func (s *jwksServer) publish(entries ...jwkEntry) {
	s.set(func(s *jwksServer) {
		if entries == nil {
			entries = []jwkEntry{}
		}
		doc, err := json.Marshal(jwksResponse{Keys: entries})
		if err != nil {
			panic(err)
		}
		s.status, s.body, s.err = http.StatusOK, string(doc), nil
	})
}

func (s *jwksServer) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func newJWKSServer(entries ...jwkEntry) (*jwksServer, *RemoteKeySource) {
	s := &jwksServer{}
	s.publish(entries...)
	return s, NewRemoteKeySource("http://cyoda.example/.well-known/jwks.json", &http.Client{Transport: s})
}

func testJWK(t *testing.T, kid string) jwkEntry {
	t.Helper()
	pub := testRSAKey(t).PublicKey
	return jwkEntry{
		Kty: "RSA", KID: kid, Use: "sig", Alg: "RS256",
		N: base64.RawURLEncoding.EncodeToString(pub.N.Bytes()), E: encodeExponent(pub.E),
	}
}

func requireKey(t *testing.T, src KeySource, want jwkEntry) {
	t.Helper()
	pub, err := src.GetKey(want.KID)
	if err != nil {
		t.Fatalf("GetKey(%s): %v", want.KID, err)
	}
	if got := base64.RawURLEncoding.EncodeToString(pub.N.Bytes()); got != want.N {
		t.Fatalf("GetKey(%s) returned another key", want.KID)
	}
}

func requireNoKey(t *testing.T, src KeySource, kid string, want error) {
	t.Helper()
	pub, err := src.GetKey(kid)
	if pub != nil || !errors.Is(err, want) {
		t.Fatalf("GetKey = %v, %v; want %v", pub, err, want)
	}
	if strings.Contains(err.Error(), kid) {
		t.Fatalf("error repeats the key id: %q", err)
	}
}

func TestRemoteKeySource_FindsNewKeyOnUnknownKid(t *testing.T) {
	first, second := testJWK(t, "first-kid"), testJWK(t, "second-kid")
	synctest.Test(t, func(t *testing.T) {
		srv, src := newJWKSServer(first)
		requireKey(t, src, first)
		requireKey(t, src, first)
		if n := srv.readCount(); n != 1 {
			t.Fatalf("%d reads for a known key, want 1", n)
		}
		srv.publish(first, second)
		time.Sleep(time.Second)
		requireKey(t, src, second)
		requireKey(t, src, first)
		if n := srv.readCount(); n != 2 {
			t.Errorf("%d reads, want 2", n)
		}
	})
}

func TestRemoteKeySource_UnknownKidsShareOneRead(t *testing.T) {
	known := testJWK(t, "known-kid")
	for name, tc := range map[string]struct {
		delay time.Duration
		want  error
	}{
		"server answers":       {delay: 100 * time.Millisecond, want: ErrKeyNotFound},
		"server never answers": {delay: time.Hour, want: ErrKeysUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, src := newJWKSServer(known)
				srv.set(func(s *jwksServer) { s.delay = tc.delay })
				start := time.Now()
				var wg sync.WaitGroup
				for range 100 {
					wg.Go(func() {
						if _, err := src.GetKey("unknown-kid"); !errors.Is(err, tc.want) {
							t.Errorf("error = %v, want %v", err, tc.want)
						}
					})
				}
				wg.Wait()
				if d := time.Since(start); d > 10*time.Second {
					t.Errorf("the callers waited %v", d)
				}
				time.Sleep(900 * time.Millisecond)
				requireNoKey(t, src, "unknown-kid", tc.want)
				if n := srv.readCount(); n != 1 {
					t.Errorf("%d reads within a second, want 1", n)
				}
				time.Sleep(100 * time.Millisecond)
				requireNoKey(t, src, "unknown-kid", tc.want)
				if n := srv.readCount(); n != 2 {
					t.Errorf("%d reads after a second, want 2", n)
				}
			})
		})
	}
}

func TestRemoteKeySource_FailedReadIsKeysUnavailable(t *testing.T) {
	key := testJWK(t, "first-kid")
	for name, change := range map[string]func(*jwksServer){
		"no connection": func(s *jwksServer) { s.err = errors.New("connection refused") },
		"no answer":     func(s *jwksServer) { s.delay = time.Hour },
		"status 503":    func(s *jwksServer) { s.status = http.StatusServiceUnavailable },
		"not JSON":      func(s *jwksServer) { s.body = "<html></html>" },
		"no key set":    func(s *jwksServer) { s.body = `{"error":"x"}` },
		"duplicate kid": func(s *jwksServer) {
			entry := strings.TrimSuffix(strings.TrimPrefix(s.body, `{"keys":[`), `]}`)
			s.body = `{"keys":[` + entry + "," + entry + `]}`
		},
		"too large": func(s *jwksServer) { s.body += strings.Repeat(" ", 1<<20) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv, src := newJWKSServer(key)
				srv.set(change)
				requireNoKey(t, src, key.KID, ErrKeysUnavailable)

				srv.publish(key)
				srv.set(func(s *jwksServer) { s.delay = 0 })
				time.Sleep(time.Second)
				requireKey(t, src, key)
			})
		})
	}
}

func TestRemoteKeySource_OutageKeepsKeysForFiveMinutes(t *testing.T) {
	key := testJWK(t, "first-kid")
	synctest.Test(t, func(t *testing.T) {
		srv, src := newJWKSServer(key)
		requireKey(t, src, key)
		srv.set(func(s *jwksServer) { s.err = errors.New("connection refused") })

		time.Sleep(5*time.Minute - time.Second)
		requireNoKey(t, src, "unknown-kid", ErrKeysUnavailable)
		requireKey(t, src, key)

		time.Sleep(time.Second)
		requireNoKey(t, src, key.KID, ErrKeysUnavailable)

		srv.publish(key)
		time.Sleep(time.Second)
		requireKey(t, src, key)
	})
}

func TestRemoteKeySource_KnownKeyDoesNotWaitForARead(t *testing.T) {
	key := testJWK(t, "first-kid")
	synctest.Test(t, func(t *testing.T) {
		srv, src := newJWKSServer(key)
		requireKey(t, src, key)
		srv.set(func(s *jwksServer) { s.delay = 3 * time.Second })
		time.Sleep(time.Second)

		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := src.GetKey("unknown-kid"); !errors.Is(err, ErrKeyNotFound) {
				t.Errorf("error = %v, want ErrKeyNotFound", err)
			}
		})
		synctest.Wait()
		start := time.Now()
		requireKey(t, src, key)
		if d := time.Since(start); d != 0 {
			t.Errorf("a known key waited %v for the read of an unknown one", d)
		}
		wg.Wait()
	})
}

func TestRemoteKeySource_WithdrawnKey(t *testing.T) {
	kept, withdrawn := testJWK(t, "kept-kid"), testJWK(t, "withdrawn-kid")
	t.Run("stops verifying within five minutes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv, src := newJWKSServer(kept, withdrawn)
			// The document is as old as the request for it, not as its arrival.
			srv.set(func(s *jwksServer) { s.delay = 4 * time.Second })
			requireKey(t, src, withdrawn)
			srv.publish(kept)
			time.Sleep(5*time.Minute - 4*time.Second)
			requireNoKey(t, src, withdrawn.KID, ErrKeyNotFound)
			requireKey(t, src, kept)
		})
	})
	t.Run("stops verifying at the next read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			srv, src := newJWKSServer(kept, withdrawn)
			requireKey(t, src, withdrawn)
			srv.publish()
			time.Sleep(time.Second)
			requireNoKey(t, src, "unknown-kid", ErrKeyNotFound)
			requireNoKey(t, src, withdrawn.KID, ErrKeyNotFound)
		})
	})
}

func TestRemoteKeySource_IgnoresKeysOfOtherUse(t *testing.T) {
	good := testJWK(t, "good-kid")
	for name, change := range map[string]func(*jwkEntry){
		"another key type":  func(e *jwkEntry) { e.Kty = "EC" },
		"an encryption key": func(e *jwkEntry) { e.Use = "enc" },
		"another algorithm": func(e *jwkEntry) { e.Alg = "RS512" },
		"a broken modulus":  func(e *jwkEntry) { e.N = "AQAB" },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bad := good
				bad.KID = "bad-kid"
				change(&bad)
				_, src := newJWKSServer(bad, good)
				requireNoKey(t, src, bad.KID, ErrKeyNotFound)
				requireKey(t, src, good)
			})
		})
	}
}

// TestRemoteKeySource_LogsSkippedSignatureKeys: a signature key this source
// cannot use is counted in the log, without its values; a key of another use is
// nothing to report.
func TestRemoteKeySource_LogsSkippedSignatureKeys(t *testing.T) {
	good := testJWK(t, "good-kid")
	encryption, algorithm, modulus, nameless := good, good, good, good
	encryption.KID, encryption.Use = "encryption-kid", "enc"
	algorithm.KID, algorithm.Alg = "algorithm-kid", "RS512"
	modulus.KID, modulus.N = "modulus-kid", "AQAB"
	nameless.KID = ""

	logOf := func(t *testing.T, entries ...jwkEntry) string {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(prev)
		_, src := newJWKSServer(entries...)
		requireKey(t, src, good)
		return buf.String()
	}

	if got := logOf(t, good, encryption); got != "" {
		t.Errorf("logged %q for a set without unusable signature keys", got)
	}
	got := logOf(t, algorithm, nameless, good, nameless, modulus)
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "count=4") {
		t.Errorf("log = %q, want one line with count=4", got)
	}
	for _, value := range []string{"algorithm-kid", "modulus-kid", "RS512", "AQAB"} {
		if strings.Contains(got, value) {
			t.Errorf("log repeats %q: %q", value, got)
		}
	}
}
