package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A model is addressed by its name, however the client percent-encodes it in
// the path: "acme%3AOrder" is the model "acme:Order".
func TestPathEncoding_ModelName(t *testing.T) {
	if testing.Short() {
		t.Skip("e2e: requires Docker + PostgreSQL")
	}
	for name, segments := range map[string][2]string{
		"e2e-enc:Order":  {"e2e-enc:Order", "e2e-enc%3AOrder"},
		"e2e-enc/Order":  {"e2e-enc%2FOrder", "e2e-enc%2FOrder"},
		"e2e-enc%2FItem": {"e2e-enc%252FItem", "%652e-enc%252FItem"},
	} {
		t.Run(name, func(t *testing.T) {
			importModel(t, segments[0], 1)
			if !modelListed(t, name) {
				t.Fatalf("no model named %q after importing it as %s", name, segments[0])
			}
			resp := doAuth(t, http.MethodPut, "/api/model/"+segments[1]+"/1/unlock", "")
			if body := readBody(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("unlock as %s: expected 200, got %d: %s", segments[1], resp.StatusCode, body)
			}
			resp = doAuth(t, http.MethodDelete, "/api/model/"+segments[1]+"/1", "")
			if body := readBody(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("delete as %s: expected 200, got %d: %s", segments[1], resp.StatusCode, body)
			}
			if modelListed(t, name) {
				t.Errorf("model %q is still there after deleting it as %s", name, segments[1])
			}
		})
	}
}

func modelListed(t *testing.T, name string) bool {
	t.Helper()
	resp := doAuth(t, http.MethodGet, "/api/model/", "")
	body := readBody(t, resp)
	var models []struct {
		ModelName string `json:"modelName"`
	}
	if err := json.Unmarshal([]byte(body), &models); err != nil {
		t.Fatalf("model list (%d): %v: %s", resp.StatusCode, err, body)
	}
	for _, m := range models {
		if m.ModelName == name {
			return true
		}
	}
	return false
}
