package observability

import (
	"context"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

type rawQueryKey struct{}

// HTTPMiddleware gives every request a server span. otelhttp records the query
// string and redacts only a few cloud signature keys, so the query, which can
// hold a secret a client put there by mistake, is taken off the request that
// otelhttp sees and put back for next.
func HTTPMiddleware(next http.Handler) http.Handler {
	traced := otelhttp.NewMiddleware("cyoda")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw, ok := r.Context().Value(rawQueryKey{}).(string); ok {
			setRawQuery(r, raw)
		}
		next.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw := r.URL.RawQuery; raw != "" {
			r = r.WithContext(context.WithValue(r.Context(), rawQueryKey{}, raw))
			setRawQuery(r, "")
		}
		traced.ServeHTTP(w, r)
	})
}

// setRawQuery gives r a URL of its own, so that no other copy of the request
// changes.
func setRawQuery(r *http.Request, raw string) {
	u := *r.URL
	u.RawQuery = raw
	r.URL = &u
}
