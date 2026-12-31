package api

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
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

// A document that cannot be built is answered with a ticket, not with the
// reason, and is built anew for the next request.
func TestPublicDocuments_BuildFails(t *testing.T) {
	docs := &documents{}
	broken := errors.New("the reason")
	w := httptest.NewRecorder()
	if doc, ok := docs.load(w, httptest.NewRequest(http.MethodGet, "/openapi.json", nil), "openapi", func() ([]byte, error) { return nil, broken }); ok {
		t.Errorf("got %q", doc)
	}
	if body := w.Body.String(); w.Code != http.StatusInternalServerError || !strings.Contains(body, `"ticket"`) {
		t.Errorf("answer %d %s, want 500 with a ticket", w.Code, body)
	}
	doc, ok := docs.load(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/openapi.json", nil), "openapi", func() ([]byte, error) { return []byte("{}"), nil })
	if !ok || string(doc) != "{}" {
		t.Errorf("then got %q, %v", doc, ok)
	}
}
