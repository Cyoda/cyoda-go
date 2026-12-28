package postgres_test

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// The soundness suites again, on a database whose entities table has an index
// for every expression an index can serve, at the paths the suite reads. Each
// such expression then reads the stored column, and the answers still have to
// be the kernel's.

// indexedPath is a path of a corpus, as jsonb and as text.
type indexedPath struct{ jsonb, text string }

// storedSortKey is an ORDER BY whose first key reads the stored column.
var storedSortKey = regexp.MustCompile(`ORDER BY cyoda_\w+\(e\.stored_doc->`)

var indexedDateTypes = []spi.DataType{spi.Year, spi.YearMonth, spi.LocalDate, spi.LocalTime, spi.LocalDateTime, spi.ZonedDateTime}

// conditionColumns are the index columns that serve a condition at p: text,
// number, boolean and each date type.
func conditionColumns(p indexedPath) []string {
	columns := []string{
		fmt.Sprintf(`((%s) COLLATE "C")`, p.text),
		fmt.Sprintf(`cyoda_jsonb_numeric(%s)`, p.jsonb),
		fmt.Sprintf(`(%s)`, p.jsonb),
	}
	for _, typ := range indexedDateTypes {
		columns = append(columns, fmt.Sprintf(`cyoda_date_key(%s, '%s')`, p.jsonb, typ))
	}
	return columns
}

// sortColumns are the index columns that serve every sort at p, in both
// directions.
func sortColumns(p indexedPath) []string {
	keys := []string{
		fmt.Sprintf(`cyoda_number_order(%s)`, p.jsonb),
		fmt.Sprintf(`cyoda_string_key(%s) COLLATE "C"`, p.jsonb),
		fmt.Sprintf(`cyoda_bool_key(%s)`, p.jsonb),
	}
	for _, typ := range indexedDateTypes {
		keys = append(keys, fmt.Sprintf(`cyoda_date_key(%s, '%s')`, p.jsonb, typ))
	}
	var columns []string
	for _, k := range keys {
		columns = append(columns, k, k+" DESC NULLS LAST")
	}
	return columns
}

// openIndexedFactory is openClockFactory's store with an index on entities
// for each of columns. Half of them carry the shipped prefix and predicate,
// half are bare.
func openIndexedFactory(t testing.TB, columns []string) *postgres.StoreFactory {
	t.Helper()
	var ddl []string
	for i, c := range columns {
		def := fmt.Sprintf(`CREATE INDEX soundness_ix_%d ON entities (%s)`, i, c)
		if i%2 == 1 {
			def = fmt.Sprintf(`CREATE INDEX soundness_ix_%d ON entities (tenant_id, model_name, model_version, %s) WHERE NOT deleted`, i, c)
		}
		ddl = append(ddl, def)
	}
	factory, closeFactory, err := openClockFactory(nil, ddl...)
	if err != nil {
		t.Fatalf("open factory: %v", err)
	}
	t.Cleanup(func() {
		if err := closeFactory(); err != nil {
			t.Errorf("close factory: %v", err)
		}
	})
	return factory
}

// The pushed predicates over the stored column select what the kernel
// matches, as over the decompressed document.
func TestPushdownSoundness_EveryIndex(t *testing.T) {
	// The field of the generated filters, and the paths it is nested in.
	var columns []string
	for _, p := range []indexedPath{
		{`doc->'v'`, `doc->>'v'`},
		{`doc->'a'->'b'`, `doc->'a'->>'b'`},
		{`doc->'tags'->0`, `doc->'tags'->>0`},
		{`doc->'obj'->'0'`, `doc->'obj'->>'0'`},
	} {
		columns = append(columns, conditionColumns(p)...)
	}
	factory := openIndexedFactory(t, columns)
	h := pushdownHarnessOver(factory)
	tenant := spi.TenantID("pushdown-tenant")
	// The forms the candidates' statements read the stored column in.
	forms := map[string]string{
		"text":    `(e.stored_doc->>'v') COLLATE "C"`,
		"number":  `cyoda_jsonb_numeric(e.stored_doc->'v')`,
		"boolean": `e.stored_doc->'v' = '`,
		"date":    `cyoda_date_key(e.stored_doc->'v', '`,
		"nested":  `e.stored_doc->'a'->`,
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	candidates := h.Candidates
	h.Candidates = func(ctx context.Context, model spi.ModelRef, f spi.Filter, pit *time.Time) ([]string, bool, error) {
		sql, _, err := postgres.EntityScanQueryOnFactoryForTest(factory, tenant, model, pit, f, nil)
		if err != nil {
			return nil, false, err
		}
		func() {
			mu.Lock()
			defer mu.Unlock()
			for name, form := range forms {
				if strings.Contains(sql, form) {
					seen[name] = true
				}
			}
		}()
		return candidates(ctx, model, f, pit)
	}
	spitest.PushdownSoundness(t, h)
	for name, form := range forms {
		if !seen[name] {
			t.Errorf("no statement read the stored column as %s: %s", name, form)
		}
	}
}

// iterateSearchFactory is a factory whose stores answer Search with what
// Iterate gives in the same order: only Iterate sorts by a key over the stored
// column.
type iterateSearchFactory struct{ *postgres.StoreFactory }

func (f iterateSearchFactory) EntityStore(ctx context.Context) (spi.EntityStore, error) {
	store, err := f.StoreFactory.EntityStore(ctx)
	return iterateSearchStore{store}, err
}

type iterateSearchStore struct{ spi.EntityStore }

func (s iterateSearchStore) Search(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	it, err := s.Iterate(ctx, spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}, filter,
		spi.IterateOptions{PointInTime: opts.PointInTime, OrderBy: opts.OrderBy})
	if err != nil {
		return nil, err
	}
	defer it.Close()
	var out []*spi.Entity
	for it.Next() {
		out = append(out, it.Entity())
	}
	return out, it.Err()
}

// The sort keys over the stored column, which Iterate reads, order as the
// kernel does, as over the decompressed document. An ordered Iterate runs
// outside a transaction only.
func TestPostgres_SortSoundness_EveryIndex(t *testing.T) {
	// The paths the sort corpus stores its values at.
	columns := slices.Concat(sortColumns(indexedPath{jsonb: `doc->'v'`}), sortColumns(indexedPath{jsonb: `doc->'in'->'v'`}))
	factory := openIndexedFactory(t, columns)
	const tenant spi.TenantID = "sort-tenant"
	spitest.SortSoundness(t, spitest.SortHarness{Factory: iterateSearchFactory{factory}, Ctx: ctxWithTenant(tenant)})

	// Every order of the suite read its key from the stored column.
	model := spi.ModelRef{EntityName: "sort-any", ModelVersion: "1"}
	for _, path := range []string{"v", "in.v"} {
		for _, desc := range []bool{false, true} {
			specs := []spi.OrderSpec{
				{Kind: spi.OrderText}, {Kind: spi.OrderNumeric}, {Kind: spi.OrderBool},
			}
			for _, typ := range indexedDateTypes {
				specs = append(specs, spi.OrderSpec{Kind: spi.OrderTemporal, Type: typ})
			}
			for _, spec := range specs {
				spec.Source, spec.Path, spec.Desc = spi.SourceData, path, desc
				sql, _, err := postgres.EntityScanQueryOnFactoryForTest(factory, tenant, model, nil, spi.Filter{}, []spi.OrderSpec{spec})
				if err != nil {
					t.Fatalf("statement: %v", err)
				}
				if !storedSortKey.MatchString(sql) {
					t.Errorf("%+v: the sort key does not read the stored column:\n%s", spec, sql)
				}
			}
		}
	}
}
