package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// The soundness suite of conditions again, on a database whose entities table has an index
// for every expression an index can serve, at the paths the suite reads. Each
// such expression then reads the stored column, and the answers still have to
// be the kernel's.

// indexedPath is a path of a corpus, as jsonb and as text.
type indexedPath struct{ jsonb, text string }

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
