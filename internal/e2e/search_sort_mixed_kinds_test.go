package e2e_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// search_sort_mixed_kinds_test.go — a data field whose types are of two kinds
// among number, boolean and string has no order: a sort on it is refused with
// 400 INVALID_FIELD_PATH, on direct and async search. A field of one kind on
// the same model sorts.
func TestSearchSort_MixedKinds_Returns400(t *testing.T) {
	const model = "e2e-search-sort-mixed-kinds"
	// d is [LOCAL_DATE, INTEGER], n is [INTEGER, STRING], k is one kind.
	setupBoundaryModel(t, model, boundaryWorkflowJSON,
		`{"d":"2024-01-01","n":5,"k":1}`,
		`{"d":7,"n":"x","k":2}`)

	for _, door := range []string{"direct", "async"} {
		t.Run(door+"/one kind sorts", func(t *testing.T) {
			path := sortedSearchPath(fmt.Sprintf("/api/search/%s/%s/1", door, model), []string{"k"})
			resp := doAuth(t, http.MethodPost, path, matchAllCond)
			if body := readBody(t, resp); resp.StatusCode != http.StatusOK {
				t.Fatalf("sort by k: status %d, want 200; body: %s", resp.StatusCode, body)
			}
		})
		for _, field := range []string{"d", "n"} {
			t.Run(door+"/"+field, func(t *testing.T) {
				path := sortedSearchPath(fmt.Sprintf("/api/search/%s/%s/1", door, model), []string{field})
				resp := doAuth(t, http.MethodPost, path, matchAllCond)
				body := readBody(t, resp)
				if resp.StatusCode != http.StatusBadRequest || problemErrorCode(body) != "INVALID_FIELD_PATH" {
					t.Fatalf("sort by %s: status %d, want 400 INVALID_FIELD_PATH; body: %s", field, resp.StatusCode, body)
				}
				if !strings.Contains(body, "cannot be sorted") {
					t.Errorf("the answer does not say the field cannot be sorted: %s", body)
				}
			})
		}
	}
}
