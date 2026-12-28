package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// commitStatement is one statement a commit runs after its stamp. what names
// it in an error.
type commitStatement struct {
	what, sql string
	args      []any
}

// runCommitStatements sends stmts to the server in one round trip, two on a
// connection that has not prepared all of them yet. The server runs them in
// order, each seeing the rows the ones before it wrote, and stops at the first
// that fails. That error is returned unclassified, with the statement's name,
// and must fail the commit. When the client gives up instead (a cancelled
// context, a lost connection), the name is that of the first statement whose
// result had not arrived, not of the one the server was running: results can
// arrive as late as the end of the batch.
func runCommitStatements(ctx context.Context, tx pgx.Tx, stmts []commitStatement) (what string, err error) {
	batch := &pgx.Batch{}
	for _, s := range stmts {
		batch.Queue(s.sql, s.args...)
	}
	results := tx.SendBatch(ctx, batch)
	for _, s := range stmts {
		if _, err := results.Exec(); err != nil {
			_ = results.Close() // reports err again
			// A statement that cannot be prepared fails the batch before any
			// statement runs, so the first Exec reports it: name its own.
			var pre pgx.ErrPreprocessingBatch
			if errors.As(err, &pre) {
				for _, failed := range stmts {
					if failed.sql == pre.SQL() {
						return failed.what, pre.Unwrap()
					}
				}
			}
			return s.what, err
		}
	}
	if err := results.Close(); err != nil {
		return "finish the commit's statements", err
	}
	return "", nil
}
