package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	genapi "github.com/cyoda/cyoda-go/api"
	"github.com/cyoda/cyoda-go/internal/api"
)

// The generator marks an exact trailing-slash route with net/http's "{$}",
// which chi would read as a path parameter.
func TestChiMux_ExactTrailingSlashPattern(t *testing.T) {
	spec, err := genapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	mux := api.NewChiMux(api.NewQueryRules(spec))
	mux.HandleFunc("GET /model/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	for path, want := range map[string]int{
		"/model/":     http.StatusNoContent,
		"/model/nope": http.StatusNotFound,
	} {
		req := withRoles(httptest.NewRequest(http.MethodGet, path, nil), "ROLE_M2M")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("GET %s: got %d, want %d", path, rec.Code, want)
		}
	}
}

// The generated binding takes a path value as the router gives it, so the
// router has to decode it, exactly once, however the client encoded the path.
func TestChiMux_DecodesPathValuesOnce(t *testing.T) {
	spec, err := genapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	mux := api.NewChiMux(api.NewQueryRules(spec))
	var name, version string
	mux.HandleFunc("DELETE /model/{entityName}/{modelVersion}", func(_ http.ResponseWriter, r *http.Request) {
		name, version = r.PathValue("entityName"), r.PathValue("modelVersion")
	})
	for segment, want := range map[string]string{
		"Order":          "Order",
		"a%20b":          "a b",
		"acme%3AOrder":   "acme:Order",
		"a%2Fb":          "a/b",
		"a%252Fb":        "a%2Fb",
		"100%25":         "100%",
		"100%25%3A":      "100%:",
		"a%2Bb+c":        "a+b+c",
		"send%20%28x%29": "send (x)",
	} {
		name, version = "", ""
		req := withRoles(httptest.NewRequest(http.MethodDelete, "/model/"+segment+"/1", nil), "ROLE_M2M")
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if name != want || version != "1" {
			t.Errorf("%s: got %q version %q, want %q version 1", segment, name, version, want)
		}
	}
}
