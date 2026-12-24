package ingest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// freshModelStore is a request-scoped model store whose cache is out of date:
// the descriptor a caller already holds is the cached one, and RefreshAndGet
// answers what storage holds (fresh), or err. It counts the fresh reads and
// records each schema extension.
type freshModelStore struct {
	recordingModelStore
	fresh *spi.ModelDescriptor
	err   error
	reads int
}

func (s *freshModelStore) RefreshAndGet(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return s.fresh, nil
}

// keyedDesc returns a descriptor whose schema declares field d with types,
// and, when any key field is given, a unique key over it recording record.
func keyedDesc(t *testing.T, level spi.ChangeLevel, fields map[string][]schema.DataType, record ...schema.DataType) *spi.ModelDescriptor {
	t.Helper()
	root := schema.NewObjectNode()
	for name, types := range fields {
		leaf := schema.NewLeafNode(types[0])
		leaf.AddScalarTypes(types[1:]...)
		root.SetChild(name, leaf)
	}
	raw, err := schema.Marshal(root)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return &spi.ModelDescriptor{
		Ref:         spi.ModelRef{EntityName: "fresh", ModelVersion: "1"},
		State:       spi.ModelLocked,
		ChangeLevel: level,
		Schema:      raw,
		UniqueKeys: []spi.UniqueKey{{
			ID:        "d-key",
			Fields:    []string{"$.d"},
			DateTypes: []spi.DateTypeSet{spi.NewDateTypeSet(record...)},
		}},
	}
}

// classOf is the status a write door answers for err: the client's own
// timeout first (as every door asks), then the class ingest gave the error.
// 0 means the error carries no class of its own (the door's catch-all).
func classOf(ctx context.Context, err error) (int, string) {
	if appErr := common.ClassifyRequestTimeout(ctx, err, common.ErrCodeTransactionTimeout); appErr != nil {
		return appErr.Status, appErr.Code
	}
	var appErr *common.AppError
	if errors.As(err, &appErr) {
		return appErr.Status, appErr.Code
	}
	return 0, ""
}

func TestValidateOrExtend_FreshRead(t *testing.T) {
	const zoned = "2024-01-01T00:00:00Z"
	localDate := []schema.DataType{schema.LocalDate}
	localDateOrString := []schema.DataType{schema.LocalDate, schema.String}

	expiredCtx := func(t *testing.T) context.Context {
		ctx, cancel := common.WithRequestTimeout(context.Background(), 1)
		t.Cleanup(cancel)
		<-ctx.Done()
		return ctx
	}

	for _, c := range []struct {
		name       string
		ctx        func(t *testing.T) context.Context
		cached     *spi.ModelDescriptor
		fresh      *spi.ModelDescriptor
		readErr    error
		data       any
		wantReads  int
		wantFresh  bool // accepted, and the fresh descriptor is returned
		wantStatus int
		wantCode   string
		wantInText string
		wantInfra  bool // carries ErrInternalSchema, for the processor-output path
	}{
		{
			name:      "accepted on the cache: no read",
			cached:    keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			data:      map[string]any{"d": "2024-01-01"},
			wantReads: 0,
		},
		{
			name:      "key field gains a date type on the cache, the fresh schema declares STRING: accepted as text",
			cached:    keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			fresh:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDateOrString}, schema.LocalDate),
			data:      map[string]any{"d": zoned},
			wantReads: 1,
			wantFresh: true,
		},
		{
			name:       "key field gains a date type on the cache and on the fresh schema: refused",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			fresh:      keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			data:       map[string]any{"d": zoned},
			wantReads:  1,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   common.ErrCodeInvalidUniqueKeyDefinition,
			wantInText: "ZONED_DATE_TIME",
		},
		{
			// A key field that gains a container branch is refused on any
			// schema the cache can lag behind: a schema only grows, so the
			// fresh one refuses too. What this row shows is that the
			// refusal is decided on the fresh read, which answers it.
			name:       "key field made non-scalar: decided on the fresh read, refused",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			fresh:      keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDateOrString}, schema.LocalDate),
			data:       map[string]any{"d": map[string]any{"x": "y"}},
			wantReads:  1,
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   common.ErrCodeInvalidUniqueKeyDefinition,
			wantInText: "not a known scalar leaf",
		},
		{
			name:      "change-level violation on the cache, field present on the fresh schema: accepted",
			cached:    keyedDesc(t, spi.ChangeLevelArrayLength, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			fresh:     keyedDesc(t, spi.ChangeLevelArrayLength, map[string][]schema.DataType{"d": localDate, "e": {schema.String}}, schema.LocalDate),
			data:      map[string]any{"d": "2024-01-01", "e": "x"},
			wantReads: 1,
			wantFresh: true,
		},
		{
			name:       "fresh read: storage unavailable",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			readErr:    spi.ErrStorageUnavailable,
			data:       map[string]any{"d": zoned},
			wantReads:  1,
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   common.ErrCodeStorageUnavailable,
			wantInfra:  true,
		},
		{
			name:       "fresh read: model not found",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			readErr:    spi.ErrNotFound,
			data:       map[string]any{"d": zoned},
			wantReads:  1,
			wantStatus: http.StatusNotFound,
			wantCode:   common.ErrCodeModelNotFound,
			wantInfra:  true,
		},
		{
			name:       "fresh read: the client's deadline passed",
			ctx:        expiredCtx,
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			readErr:    context.DeadlineExceeded,
			data:       map[string]any{"d": zoned},
			wantReads:  1,
			wantStatus: http.StatusRequestTimeout,
			wantCode:   common.ErrCodeTransactionTimeout,
			wantInfra:  true,
		},
		{
			name:       "fresh read: any other failure",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			readErr:    errors.New("connection reset"),
			data:       map[string]any{"d": zoned},
			wantReads:  1,
			wantStatus: http.StatusInternalServerError,
			wantCode:   common.ErrCodeServerError,
			wantInfra:  true,
		},
		{
			name:       "root is no object: refused without a read",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			data:       []any{"x"},
			wantReads:  0,
			wantInText: "expected object",
		},
		{
			name:       "field name the path grammar cannot address: refused without a read",
			cached:     keyedDesc(t, spi.ChangeLevelStructural, map[string][]schema.DataType{"d": localDate}, schema.LocalDate),
			data:       map[string]any{"first name": "x"},
			wantReads:  0,
			wantStatus: http.StatusBadRequest,
			wantCode:   common.ErrCodeValidationFailed,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			if c.ctx != nil {
				ctx = c.ctx(t)
			}
			store := &freshModelStore{fresh: c.fresh, err: c.readErr}
			got, err := ValidateOrExtend(ctx, store, c.cached, c.data)

			if store.reads != c.wantReads {
				t.Errorf("fresh reads = %d; want %d", store.reads, c.wantReads)
			}
			if len(store.deltas) != 0 {
				t.Errorf("the schema was extended: %v", store.deltas)
			}
			refused := c.wantStatus != 0 || c.wantInText != ""
			if !refused {
				if err != nil {
					t.Fatalf("ValidateOrExtend = %v; want accepted", err)
				}
				want := c.cached
				if c.wantFresh {
					want = c.fresh
				}
				if got != want {
					t.Errorf("returned descriptor is not the one the write was decided on (fresh: %v)", c.wantFresh)
				}
				return
			}
			if err == nil {
				t.Fatal("ValidateOrExtend accepted the write; want it refused")
			}
			status, code := classOf(ctx, err)
			if status != c.wantStatus || code != c.wantCode {
				t.Errorf("class = %d %q; want %d %q (err: %v)", status, code, c.wantStatus, c.wantCode, err)
			}
			if c.wantInText != "" && !strings.Contains(err.Error(), c.wantInText) {
				t.Errorf("error %q does not name %q", err, c.wantInText)
			}
			if prefix := "schema change would invalidate unique key: "; c.wantCode == common.ErrCodeInvalidUniqueKeyDefinition &&
				!strings.Contains(err.Error(), prefix) {
				t.Errorf("error %q does not say %q", err, prefix)
			}
			if got := errors.Is(err, ErrInternalSchema); got != c.wantInfra {
				t.Errorf("errors.Is(err, ErrInternalSchema) = %v; want %v", got, c.wantInfra)
			}
		})
	}
}

// A PATCH validates strictly against the model. A field the cached schema does
// not declare but the fresh one does is accepted; one neither declares is
// refused, after one fresh read.
func TestValidateStrict_FreshRead(t *testing.T) {
	cached := keyedDesc(t, "", map[string][]schema.DataType{"d": {schema.LocalDate}}, schema.LocalDate)
	fresh := keyedDesc(t, "", map[string][]schema.DataType{"d": {schema.LocalDate}, "e": {schema.String}}, schema.LocalDate)

	store := &freshModelStore{fresh: fresh}
	if err := ValidateStrict(context.Background(), store, cached, map[string]any{"d": "2024-01-01", "e": "x"}); err != nil {
		t.Fatalf("ValidateStrict = %v; want accepted on the fresh schema", err)
	}
	if store.reads != 1 {
		t.Errorf("fresh reads = %d; want 1", store.reads)
	}

	store = &freshModelStore{fresh: fresh}
	err := ValidateStrict(context.Background(), store, cached, map[string]any{"d": "2024-01-01", "f": "x"})
	if err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("ValidateStrict = %v; want a validation failure", err)
	}
	if store.reads != 1 {
		t.Errorf("fresh reads = %d; want 1", store.reads)
	}

	store = &freshModelStore{fresh: fresh}
	if err := ValidateStrict(context.Background(), store, cached, map[string]any{"d": "2024-01-01"}); err != nil {
		t.Fatalf("ValidateStrict = %v; want accepted on the cache", err)
	}
	if store.reads != 0 {
		t.Errorf("fresh reads = %d; want 0 for a write the cache accepts", store.reads)
	}
}
