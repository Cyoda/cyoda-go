package common

import (
	"cmp"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// deadlineRecorder records the write deadlines set, as seconds from now and 0
// for none.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	set []int
}

func (r *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	seconds := 0
	if !t.IsZero() {
		seconds = int(time.Until(t).Round(time.Second) / time.Second)
	}
	r.set = append(r.set, seconds)
	return nil
}

func TestLimitUnverified(t *testing.T) {
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("no"))
	}
	answer := func(w http.ResponseWriter, r *http.Request) { MarkVerified(r.Context()); _, _ = w.Write([]byte("yes")) }
	for name, tc := range map[string]struct {
		handler      http.HandlerFunc
		proto        int
		writeTimeout time.Duration
		want         []int // the last one counts
	}{
		"unverified":                     {refuse, 2, 0, []int{0, 5}},
		"verified":                       {answer, 2, 0, []int{0}},
		"HTTP/1.1":                       {refuse, 1, 0, []int{0}},
		"longer write timeout":           {refuse, 2, time.Minute, []int{5}},
		"longer write timeout, verified": {answer, 2, time.Minute, nil},
		"shorter write timeout":          {refuse, 2, time.Second, nil},
		"longer write timeout, HTTP/1.1": {refuse, 1, time.Minute, nil},
		"nothing written":                {func(http.ResponseWriter, *http.Request) {}, 2, 0, []int{0}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := &http.Server{Handler: tc.handler, WriteTimeout: tc.writeTimeout}
			LimitUnverified(srv)
			if want := cmp.Or(tc.writeTimeout, UnverifiedTime); srv.WriteTimeout != want {
				t.Errorf("the server's write timeout is %v", srv.WriteTimeout)
			}
			w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.ProtoMajor = tc.proto
			srv.Handler.ServeHTTP(w, r)
			if !slices.Equal(w.set, tc.want) {
				t.Errorf("write deadlines %v, want %v", w.set, tc.want)
			}
		})
	}
}
