package sqlite

import (
	"context"
	"database/sql"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

// ClassifyErrorForTest exposes classifyError for unit tests.
var ClassifyErrorForTest = classifyError

// ClassifyRejectionForTest exposes classifyRejection for unit tests.
var ClassifyRejectionForTest = classifyRejection

// ClassifyClaimErrorForTest exposes classifyClaimError for unit tests
// verifying the ErrUniqueViolation vs ErrConflict discrimination.
var ClassifyClaimErrorForTest = classifyClaimError

// DBForTest returns the underlying *sql.DB for diagnostic queries in tests
// (e.g. counting rows in unique_claims).
func DBForTest(f *StoreFactory) *sql.DB {
	return f.db
}

// ReadDBForTest returns the dedicated reader *sql.DB, so tests can assert on
// its pool sizing and per-connection PRAGMA configuration.
func ReadDBForTest(f *StoreFactory) *sql.DB {
	return f.readDB
}

// ReaderPoolSizeForTest reports the reader-pool size THIS factory was built
// with, so tests can walk every pooled connection without duplicating the
// sizing rule — which is now config-driven (CYODA_SQLITE_READER_POOL_SIZE)
// rather than a single global formula.
func ReaderPoolSizeForTest(f *StoreFactory) int {
	return f.cfg.readerPoolSize()
}

// GetPageDirectQueryForTest is the exact SQL getPageDirect executes. Exported
// so the EXPLAIN QUERY PLAN test asserts the plan of the production query
// rather than a hand-copied transcription of it.
const GetPageDirectQueryForTest = getPageDirectQuery

// GetVersionByTransactionQueryForTest is the exact SQL GetVersionByTransaction
// executes — exported for the same reason as GetPageDirectQueryForTest.
const GetVersionByTransactionQueryForTest = getVersionByTransactionQuery

// SearchResultsChunkSizeForTest is SaveResults' per-transaction batch size, so
// fencing tests can land exactly on a chunk boundary.
const SearchResultsChunkSizeForTest = searchResultsChunkSize

// SearchCandidateIDsForTest returns the ids the statement of a committed
// Search selects for filter, at pit when it is not nil, before the Go re-check,
// and whether the plan is exact (nothing is re-checked). It runs the statement
// searchCommitted runs, with a limit no test reaches.
func SearchCandidateIDsForTest(f *StoreFactory, ctx context.Context, tenantID spi.TenantID, model spi.ModelRef, filter spi.Filter, pit *time.Time) (ids []string, exact bool, err error) {
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: tenantID, tm: f.tm, cfg: f.cfg}
	plan, err := planFor(filter, rowsAt(pit))
	if err != nil {
		return nil, false, err
	}
	query, args, err := s.committedSearchQuery(plan, spi.SearchOptions{
		ModelName: model.EntityName, ModelVersion: model.ModelVersion, PointInTime: pit, Limit: 1_000_000,
	})
	if err != nil {
		return nil, false, err
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEntity(rows)
		if err != nil {
			return nil, false, err
		}
		ids = append(ids, e.Meta.ID)
	}
	return ids, plan.residual == nil, rows.Err()
}

// CommittedLogLenForTest reports the length of the factory's committed log.
func CommittedLogLenForTest(f *StoreFactory) int {
	return f.tm.CommittedLogLen()
}

// CommittedSearchQueryForTest is the statement, and its arguments, a Search
// outside a transaction runs for filter and opts in tenantID.
func CommittedSearchQueryForTest(f *StoreFactory, tenantID spi.TenantID, filter spi.Filter, opts spi.SearchOptions) (string, []any, error) {
	s := &entityStore{db: f.db, readDB: f.readDB, tenantID: tenantID, tm: f.tm, cfg: f.cfg}
	plan, err := s.committedPlan(filter, opts)
	if err != nil {
		return "", nil, err
	}
	return s.committedSearchQuery(plan, opts)
}
