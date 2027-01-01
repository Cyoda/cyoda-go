package entity

import (
	"context"
	"errors"
	"net/http"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/search"
)

// TestPlanDeleteSelection_RefreshableUnknownPath_Succeeds: planDeleteSelection's
// cached fields know only "a"; the store's refresh reveals a second field "b",
// which a peer node added and the condition names. One bounded refresh must be
// enough to accept it, as on search.
func TestPlanDeleteSelection_RefreshableUnknownPath_Succeeds(t *testing.T) {
	h := &Handler{}
	ref := spi.ModelRef{EntityName: "E", ModelVersion: "1"}
	stale := buildDescriptorWithFields(t, ref, "a")
	fresh := buildDescriptorWithFields(t, ref, "a", "b")
	ms := &refreshingStore{
		getQueue:     []*spi.ModelDescriptor{stale},
		refreshQueue: []*spi.ModelDescriptor{fresh},
	}

	cond, err := predicate.ParseCondition([]byte(`{"type":"simple","jsonPath":"$.b","operatorType":"EQUALS","value":"x"}`))
	if err != nil {
		t.Fatalf("ParseCondition: %v", err)
	}

	_, planErr := h.planDeleteSelection(context.Background(), ms, ref, cond)
	if planErr != nil {
		t.Fatalf("expected the refreshable field path to be accepted, got %v", planErr)
	}
	if ms.RefreshCount() != 1 {
		t.Errorf("expected exactly 1 refresh (bounded), got %d", ms.RefreshCount())
	}
}

// TestPlanDeleteSelection_GenuinelyUnknownPath_StillRejects is the negative
// counterpart: a field absent from BOTH the cached and the refreshed
// descriptor is still rejected as INVALID_FIELD_PATH, and the refresh
// remains bounded to one attempt.
func TestPlanDeleteSelection_GenuinelyUnknownPath_StillRejects(t *testing.T) {
	h := &Handler{}
	ref := spi.ModelRef{EntityName: "E", ModelVersion: "1"}
	stale := buildDescriptorWithFields(t, ref, "a")
	stillStale := buildDescriptorWithFields(t, ref, "a")
	ms := &refreshingStore{
		getQueue:     []*spi.ModelDescriptor{stale},
		refreshQueue: []*spi.ModelDescriptor{stillStale},
	}

	cond, err := predicate.ParseCondition([]byte(`{"type":"simple","jsonPath":"$.doesNotExist","operatorType":"EQUALS","value":"x"}`))
	if err != nil {
		t.Fatalf("ParseCondition: %v", err)
	}

	_, planErr := h.planDeleteSelection(context.Background(), ms, ref, cond)
	var appErr *common.AppError
	if !errors.As(planErr, &appErr) {
		t.Fatalf("got err %v, want *common.AppError", planErr)
	}
	if appErr.Status != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", appErr.Status, http.StatusBadRequest)
	}
	if appErr.Code != common.ErrCodeInvalidFieldPath {
		t.Errorf("code = %s, want %s", appErr.Code, common.ErrCodeInvalidFieldPath)
	}
	if ms.RefreshCount() != 1 {
		t.Errorf("expected exactly 1 refresh (bounded), got %d", ms.RefreshCount())
	}
}

// TestPlanDeleteSelection_SchemaLessModel_RejectsTheDataPath: a model declaring
// no fields is a model in which the named path does not exist, so the
// condition is refused as on search.
func TestPlanDeleteSelection_SchemaLessModel_RejectsTheDataPath(t *testing.T) {
	h := &Handler{}
	ref := spi.ModelRef{EntityName: "E", ModelVersion: "1"}
	// A descriptor carrying no schema at all — not an empty schema.
	bare := &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked}
	ms := &refreshingStore{
		getQueue:     []*spi.ModelDescriptor{bare},
		refreshQueue: []*spi.ModelDescriptor{bare},
	}

	cond, err := predicate.ParseCondition([]byte(`{"type":"simple","jsonPath":"$.name","operatorType":"EQUALS","value":"x"}`))
	if err != nil {
		t.Fatalf("ParseCondition: %v", err)
	}

	_, planErr := h.planDeleteSelection(context.Background(), ms, ref, cond)
	var appErr *common.AppError
	if !errors.As(planErr, &appErr) {
		t.Fatalf("conditional delete accepted a data path against a model declaring "+
			"no fields (err = %v); /search/direct rejects it 400 INVALID_FIELD_PATH", planErr)
	}
	if appErr.Code != common.ErrCodeInvalidFieldPath {
		t.Errorf("code = %q, want %q", appErr.Code, common.ErrCodeInvalidFieldPath)
	}
}

// TestPlanDeleteSelection_SchemaRefreshFailure_ReturnsInfraNot400 pins the
// review-round finding that this endpoint (conditional DELETE) shares the
// same 400→5xx flip as search: when the bounded refresh
// itself FAILS (as opposed to succeeding and simply confirming the field is
// unknown), planDeleteSelection must report infrastructure, not the
// client-facing 400 INVALID_FIELD_PATH TestPlanDeleteSelection_GenuinelyUnknownPath_StillRejects
// pins for a genuinely-unknown path. A failed refresh cannot tell "the
// model store is down" apart from "the field really isn't declared" — that
// ambiguity is the caller's dependency failing, not the caller's own
// mistake.
func TestPlanDeleteSelection_SchemaRefreshFailure_ReturnsInfraNot400(t *testing.T) {
	h := &Handler{}
	ref := spi.ModelRef{EntityName: "E", ModelVersion: "1"}
	stale := buildDescriptorWithFields(t, ref, "a")
	ms := &failingModelStore{
		refreshingStore: &refreshingStore{getQueue: []*spi.ModelDescriptor{stale}},
		refreshErr:      errors.New("connection refused"),
	}

	cond, err := predicate.ParseCondition([]byte(`{"type":"simple","jsonPath":"$.b","operatorType":"EQUALS","value":"x"}`))
	if err != nil {
		t.Fatalf("ParseCondition: %v", err)
	}

	_, planErr := h.planDeleteSelection(context.Background(), ms, ref, cond)
	if planErr == nil {
		t.Fatal("expected an error: the refresh failed, so $.b's status is unknown")
	}
	var appErr *common.AppError
	if errors.As(planErr, &appErr) {
		t.Fatalf("must NOT be a pre-classified *common.AppError (that would let a 400 leak through "+
			"instead of classifyError's 5xx catch-all); got: %+v", appErr)
	}
	if !errors.Is(planErr, search.ErrPathRefreshInfra) {
		t.Errorf("expected errors.Is(planErr, search.ErrPathRefreshInfra), got: %v", planErr)
	}
}
