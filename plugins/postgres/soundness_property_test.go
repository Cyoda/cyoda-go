package postgres_test

import (
	"context"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"

	"github.com/cyoda/cyoda-go/plugins/postgres"
)

// pushdownHarness is a store on a database of its own, stamping from the
// database's clock.
func pushdownHarness(t testing.TB) spitest.PushdownHarness {
	t.Helper()
	factory, closeFactory, err := openClockFactory(nil)
	if err != nil {
		t.Fatalf("open factory: %v", err)
	}
	t.Cleanup(func() {
		if err := closeFactory(); err != nil {
			t.Errorf("close factory: %v", err)
		}
	})
	return pushdownHarnessOver(factory)
}

// pushdownHarnessOver is the harness over factory, whose candidates are the
// rows Search's own statement selects before the re-check.
func pushdownHarnessOver(factory *postgres.StoreFactory) spitest.PushdownHarness {
	const tenant spi.TenantID = "pushdown-tenant"
	return spitest.PushdownHarness{
		Factory: factory,
		Ctx:     ctxWithTenant(tenant),
		Candidates: func(ctx context.Context, model spi.ModelRef, f spi.Filter, pit *time.Time) ([]string, bool, error) {
			return postgres.SearchCandidateIDsForTest(factory, ctx, tenant, model, f, pit)
		},
	}
}

// The pushed WHERE never loses a row the kernel matches, an exact plan selects
// no other row, and Search returns what the kernel matches.
func TestPushdownSoundness(t *testing.T) {
	spitest.PushdownSoundness(t, pushdownHarness(t))
}

func FuzzPushdown(f *testing.F) {
	spitest.FuzzPushdown(f, pushdownHarness(f))
}
