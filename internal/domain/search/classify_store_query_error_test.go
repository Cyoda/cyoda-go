package search_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/platformclock"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// classify_store_query_error_test.go pins how the sentinels of a filter that a
// backend cannot evaluate reach the client. spi.Prepare refuses such a filter,
// in every backend:
//
//   - spi.ErrOperandTypeMismatch: an operand with no type on its field. 400
//     CONDITION_TYPE_MISMATCH, the code the request boundary gives the same
//     leaf. spi.Prepare wraps spi.ErrUnevaluableLeaf beside it.
//   - spi.ErrUnevaluableLeaf / spi.ErrInvalidPattern: any other leaf that
//     cannot be evaluated. 400 INVALID_CONDITION.
//
// Unclassified, each would default to 500 SERVER_ERROR with a ticket, for what
// is a malformed request.
//
// The boundary runs the same admission as the kernel, so on one schema a leaf
// that clears it also prepares. The classifier answers for the cases where
// the two do not see the same schema (an async job runs later than its submit)
// and for a backend that executes a search itself. Neither can be produced
// over HTTP on demand, so there is no cross-backend parity scenario for it;
// the stubbed stores below produce the errors.

// TestClassifyStoreQueryError_UnrelatedError_ReturnsNil pins the "does not
// swallow everything" half of the classifier's contract: an error with no
// known sentinel in its chain must come back nil so the caller's own
// fallback (a plain 500) still applies.
func TestClassifyStoreQueryError_UnrelatedError_ReturnsNil(t *testing.T) {
	err := fmt.Errorf("some unrelated storage failure")
	if got := search.ClassifyStoreQueryError(err); got != nil {
		t.Fatalf("ClassifyStoreQueryError(unrelated) = %v, want nil", got)
	}
}

// TestClassifyStoreQueryError_Nil_ReturnsNil is the trivial input case every
// call site relies on (`if appErr := ClassifyStoreQueryError(err); appErr !=
// nil`) to fall through cleanly when there was no error at all.
func TestClassifyStoreQueryError_Nil_ReturnsNil(t *testing.T) {
	if got := search.ClassifyStoreQueryError(nil); got != nil {
		t.Fatalf("ClassifyStoreQueryError(nil) = %v, want nil", got)
	}
}

func TestClassifyStoreQueryError_SPIUnevaluableLeaf_MapsTo400InvalidCondition(t *testing.T) {
	err := fmt.Errorf("plugin detail: %w", spi.ErrUnevaluableLeaf)
	appErr := search.ClassifyStoreQueryError(err)
	if appErr == nil {
		t.Fatal("ClassifyStoreQueryError(spi.ErrUnevaluableLeaf) = nil, want a classified AppError")
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeInvalidCondition {
		t.Errorf("got %d/%q, want 400/%s", appErr.Status, appErr.Code, common.ErrCodeInvalidCondition)
	}
	if !errors.Is(appErr, spi.ErrUnevaluableLeaf) {
		t.Error("errors.Is(appErr, spi.ErrUnevaluableLeaf) = false; WithCause must preserve the sentinel")
	}
}

func TestClassifyStoreQueryError_SPIInvalidPattern_MapsTo400InvalidCondition(t *testing.T) {
	err := fmt.Errorf("plugin detail: %w", spi.ErrInvalidPattern)
	appErr := search.ClassifyStoreQueryError(err)
	if appErr == nil {
		t.Fatal("ClassifyStoreQueryError(spi.ErrInvalidPattern) = nil, want a classified AppError")
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeInvalidCondition {
		t.Errorf("got %d/%q, want 400/%s", appErr.Status, appErr.Code, common.ErrCodeInvalidCondition)
	}
	if !errors.Is(appErr, spi.ErrInvalidPattern) {
		t.Error("errors.Is(appErr, spi.ErrInvalidPattern) = false; WithCause must preserve the sentinel")
	}
}

// TestClassifyStoreQueryError_OperandTypeMismatch: the error is the one
// spi.Prepare returns, which wraps spi.ErrUnevaluableLeaf too; the mismatch
// decides the code, and its detail reaches the client.
func TestClassifyStoreQueryError_OperandTypeMismatch(t *testing.T) {
	_, prepErr := spi.Prepare(spi.Filter{
		Op: spi.FilterEq, Source: spi.SourceData, Path: "price", Value: "7", Declared: []spi.DataType{spi.Double},
	})
	if !errors.Is(prepErr, spi.ErrUnevaluableLeaf) || !errors.Is(prepErr, spi.ErrOperandTypeMismatch) {
		t.Fatalf("spi.Prepare = %v, want both sentinels", prepErr)
	}
	appErr := search.ClassifyStoreQueryError(fmt.Errorf("plugin detail: %w", prepErr))
	if appErr == nil {
		t.Fatal("got nil, want a classified AppError")
	}
	if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeConditionTypeMismatch {
		t.Errorf("got %d/%q, want 400/%s", appErr.Status, appErr.Code, common.ErrCodeConditionTypeMismatch)
	}
	if !errors.Is(appErr, spi.ErrOperandTypeMismatch) {
		t.Error("the sentinel must stay reachable through the cause")
	}
	for _, want := range []string{`"price"`, "string operand", "[DOUBLE]"} {
		if !strings.Contains(appErr.Message, want) {
			t.Errorf("message %q does not contain %q", appErr.Message, want)
		}
	}
	if strings.Contains(appErr.Message, "plugin detail") {
		t.Errorf("message %q carries the backend's own wrapping", appErr.Message)
	}
}

// ---------------------------------------------------------------------------
// The store route: EntityStore.Search.
// ---------------------------------------------------------------------------
//
// A synchronous search has one route. The unbounded Iterate route is the
// async executor's, and its own classification is pinned by
// TestAsyncSearchJob_StoreSentinelIsClassified below.

func TestSearch_SearcherSPISentinels_MapTo400(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"UnevaluableLeaf", spi.ErrUnevaluableLeaf},
		{"InvalidPattern", spi.ErrInvalidPattern},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, ctx, ref := newStubSearcherService(t, func(_ context.Context, _ spi.Filter, _ spi.SearchOptions) ([]*spi.Entity, error) {
				return nil, fmt.Errorf("plugin detail: %w", tc.err)
			})
			cond := &predicate.SimpleCondition{JsonPath: "$.name", OperatorType: "EQUALS", Value: "Alice"}
			_, err := svc.Search(ctx, ref, cond, search.SearchOptions{Limit: 10})

			var appErr *common.AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("want *common.AppError, got %T: %v", err, err)
			}
			if appErr.Status != http.StatusBadRequest || appErr.Code != common.ErrCodeInvalidCondition {
				t.Errorf("got %d/%q, want 400/%s", appErr.Status, appErr.Code, common.ErrCodeInvalidCondition)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("errors.Is(err, %v) = false; WithCause must preserve the sentinel", tc.err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// A field with no declared type: a bare leaf ({"kind":"LEAF"}, no "types").
// ---------------------------------------------------------------------------

// saveBareLeafModel registers a model whose single field is a bare
// {"kind":"LEAF"} node — present (a known path) but carrying NO declared
// scalar type.
func saveBareLeafModel(t *testing.T, ctx context.Context, factory *memory.StoreFactory, ref spi.ModelRef, field string) {
	t.Helper()
	raw := []byte(fmt.Sprintf(`{"kind":"OBJECT","children":{%q:{"kind":"LEAF"}}}`, field))
	node, err := schema.Unmarshal(raw)
	if err != nil {
		t.Fatalf("schema.Unmarshal: %v", err)
	}
	ms, err := factory.ModelStore(ctx)
	if err != nil {
		t.Fatalf("ModelStore: %v", err)
	}
	marshalled, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	if err := ms.Save(ctx, &spi.ModelDescriptor{Ref: ref, Schema: marshalled}); err != nil {
		t.Fatalf("Save model: %v", err)
	}
	if err := ms.Lock(ctx, ref); err != nil {
		t.Fatalf("Lock model: %v", err)
	}
}

// TestSearch_FieldWithoutDeclaredType_Refused: no operand has a type on a field
// that declares none, so both search surfaces refuse the leaf, and no job is
// created for it.
func TestSearch_FieldWithoutDeclaredType_Refused(t *testing.T) {
	base := memory.NewStoreFactory()
	defer base.Close()
	ctx := tenantCtx("tenant-1")
	ref := spi.ModelRef{EntityName: "widget", ModelVersion: "1"}
	saveBareLeafModel(t, ctx, base, ref, "score")

	searchStore, _ := base.AsyncSearchStore(context.Background())
	svc := search.NewSearchService(cachedFactory(base), common.NewTestUUIDGenerator(), searchStore, newTestConsistency(t, base), platformclock.Real())
	cond := &predicate.SimpleCondition{JsonPath: "$.score", OperatorType: "EQUALS", Value: float64(5)}

	_, err := svc.Search(ctx, ref, cond, search.SearchOptions{Limit: 10})
	assertAppErrorCode(t, err, common.ErrCodeConditionTypeMismatch)

	jobID, err := svc.SubmitAsync(ctx, ref, cond, search.SearchOptions{Limit: 10})
	assertAppErrorCode(t, err, common.ErrCodeConditionTypeMismatch)
	if jobID != "" {
		t.Errorf("jobID = %q, want no job", jobID)
	}

	presence := &predicate.SimpleCondition{JsonPath: "$.score", OperatorType: "IS_NULL"}
	if _, err := svc.Search(ctx, ref, presence, search.SearchOptions{Limit: 10}); err != nil {
		t.Errorf("IS_NULL: %v, want accepted", err)
	}
}

// captureSlog redirects the default logger into a buffer at DEBUG threshold
// (so a demoted-from-WARN log line is still captured) for the duration of a
// single call, and restores the previous default afterward.
func captureSlog(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)
	f()
	return buf.String()
}

// TestClassifyStoreQueryError_UnevaluableLeafLogSeverity: a leaf the kernel
// refuses is a client error and is logged as one. spi.ErrInvalidPattern is
// different: the boundary runs the kernel's own pattern check before any query
// reaches a backend, so reaching it there is a genuine inconsistency.
func TestClassifyStoreQueryError_UnevaluableLeafLogSeverity(t *testing.T) {
	// The classifier logs nothing itself; the level it puts on the error is
	// the level the door's funnel writes the refusal's one line at.
	level := func(t *testing.T, err error) slog.Level {
		t.Helper()
		if out := captureSlog(t, func() { err = search.ClassifyStoreQueryError(err) }); out != "" {
			t.Errorf("the classifier logged the refusal itself: %s", out)
		}
		var appErr *common.AppError
		if !errors.As(err, &appErr) {
			t.Fatalf("classified error %v is not an *AppError", err)
		}
		return appErr.OperationalLogLevel()
	}
	t.Run("spi.ErrUnevaluableLeaf is not logged as an alarm", func(t *testing.T) {
		err := fmt.Errorf("plugin detail: %w", spi.ErrUnevaluableLeaf)
		if got := level(t, err); got != slog.LevelInfo {
			t.Errorf("level = %v, want INFO for a client error", got)
		}
	})

	t.Run("spi.ErrOperandTypeMismatch is not logged as an alarm", func(t *testing.T) {
		if got := level(t, fmt.Errorf("plugin detail: %w", spi.ErrOperandTypeMismatch)); got != slog.LevelInfo {
			t.Errorf("level = %v, want INFO for a client error", got)
		}
	})

	t.Run("spi.ErrInvalidPattern is a WARN: a genuine boundary/backend disagreement", func(t *testing.T) {
		if got := level(t, fmt.Errorf("plugin detail: %w", spi.ErrInvalidPattern)); got != slog.LevelWarn {
			t.Errorf("level = %v, want WARN — the pre-validated pattern and the kernel disagree", got)
		}
	})

	t.Run("spi.ErrInvalidFilterPath is a WARN", func(t *testing.T) {
		if got := level(t, fmt.Errorf("plugin detail: %w", spi.ErrInvalidFilterPath)); got != slog.LevelWarn {
			t.Errorf("level = %v, want WARN", got)
		}
	})
}
