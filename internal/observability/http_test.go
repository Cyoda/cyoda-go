package observability_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/cyoda/cyoda-go/internal/observability"
)

// A client can put a secret in a query string by mistake. The request is
// refused, and the secret must not reach the trace collector either.
func TestHTTPMiddleware_QueryStaysOutOfTheSpan(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	const target = "/api/tenants/acme/oauth/token?client_secret=hunter2"
	var gotURL, gotForm string
	h := observability.HTTPMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotURL, gotForm = r.URL.String(), r.FormValue("client_secret")
	}))
	req := httptest.NewRequest(http.MethodPost, target, nil)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if gotURL != target || gotForm != "hunter2" {
		t.Errorf("the handler got %q (form value %q), want the request's own query", gotURL, gotForm)
	}
	if req.URL.String() != target {
		t.Errorf("the caller's request was changed to %q", req.URL)
	}
	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	path := ""
	for _, a := range spans[0].Attributes() {
		if a.Key == "url.path" {
			path = a.Value.AsString()
		}
		if strings.Contains(a.Value.Emit(), "hunter2") {
			t.Errorf("span attribute %s holds the query: %s", a.Key, a.Value.Emit())
		}
	}
	if path != "/api/tenants/acme/oauth/token" {
		t.Errorf("url.path = %q", path)
	}
}
