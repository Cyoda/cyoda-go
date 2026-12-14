package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/spitest"
	"github.com/cyoda/cyoda-go/plugins/sqlite"
)

// pushdownHarness is a fresh store on the wall clock, whose candidates are the
// rows Search's own statement selects before the re-check.
func pushdownHarness(t testing.TB) spitest.PushdownHarness {
	t.Helper()
	factory, err := sqlite.NewStoreFactoryForTest(context.Background(), filepath.Join(t.TempDir(), "pushdown.db"))
	if err != nil {
		t.Fatalf("create factory: %v", err)
	}
	t.Cleanup(func() { _ = factory.Close() })
	return spitest.PushdownHarness{
		Factory: factory,
		Ctx:     testCtx("tenant-1"),
		Candidates: func(ctx context.Context, model spi.ModelRef, f spi.Filter, pit *time.Time) ([]string, bool, error) {
			return sqlite.SearchCandidateIDsForTest(factory, ctx, "tenant-1", model, f, pit)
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
