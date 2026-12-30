package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/cyoda/cyoda-go/cmd/cyoda/help"
)

// discardWriter is a client that takes everything and keeps nothing.
type discardWriter struct {
	header http.Header
	bytes  int
}

func (w *discardWriter) Header() http.Header         { return w.header }
func (w *discardWriter) WriteHeader(int)             {}
func (w *discardWriter) Write(p []byte) (int, error) { w.bytes += len(p); return len(p), nil }

// Anyone can ask for these documents, many times on one connection. A copy for
// each request would hold megabytes for a few bytes sent.
func TestPublicDocuments_AreNotBuiltForEachRequest(t *testing.T) {
	mux := http.NewServeMux()
	RegisterDiscoveryRoutes(mux, "/api")
	RegisterHelpRoutes(mux, help.DefaultTree, "/api", "v")
	for _, path := range []string{"/openapi.json", "/api/help", "/api/help/workflows", "/api/help/openapi/json"} {
		t.Run(path, func(t *testing.T) {
			get := func() int {
				w := &discardWriter{header: http.Header{}}
				mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				return w.bytes
			}
			size := get()
			if size < 10_000 {
				t.Fatalf("answered %d bytes, want the document", size)
			}
			const requests = 20
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range requests {
				get()
			}
			runtime.ReadMemStats(&after)
			if each := int(after.TotalAlloc-before.TotalAlloc) / requests; each > size/2 {
				t.Errorf("allocates %d bytes for an answer of %d", each, size)
			}
		})
	}
}

type goneWriter struct{ discardWriter }

func (w *goneWriter) Write([]byte) (int, error) { return 0, http.ErrHandlerTimeout }

// A client that leaves, or does not read, is no failure of this node.
func TestHelp_ClientThatLeavesIsNotAnError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	mux := http.NewServeMux()
	RegisterHelpRoutes(mux, help.DefaultTree, "", "v")
	for _, path := range []string{"/help", "/help/workflows", "/help/openapi/json"} {
		mux.ServeHTTP(&goneWriter{discardWriter{header: http.Header{}}}, httptest.NewRequest(http.MethodGet, path, nil))
	}
	if logs.Len() != 0 {
		t.Errorf("logged %s", &logs)
	}
}
