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
