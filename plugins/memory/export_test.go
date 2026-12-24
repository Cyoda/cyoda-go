package memory

import (
	"context"

	spi "github.com/cyoda/cyoda-go-spi"
)

// CommittedLogLenForTest returns the length of f's committed log. The SQLite
// plugin exports the same helper, so the two backends' task tests share one
// body.
func CommittedLogLenForTest(f *StoreFactory) int {
	return f.txManager.CommittedLogLen()
}

// CommittedRowIDsForTest returns the ids of the committed entities a Search
// outside a transaction applies filter to, before the filter is applied.
func CommittedRowIDsForTest(es spi.EntityStore, ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]string, error) {
	s := es.(*EntityStore)
	rows, err := s.committedRows(ctx, spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}, filter, opts)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, e := range rows {
		ids[i] = e.Meta.ID
	}
	return ids, nil
}
