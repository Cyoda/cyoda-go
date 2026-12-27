package sqlite

import (
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
)

// committedPlan is the plan of a search of the committed rows (searchCommitted):
// the filter's (planFor), and, at the current state, when its EQUALS leaves
// cover one of opts.UniqueKeys (spi.PlanKeyLookup), the key lookup ANDed with
// it (keyLookupSQL). The filter's conditions stay, so the lookup changes only
// how rows are found: it selects a superset of the rows they match.
//
// The claims hold the current committed state, so a point-in-time search
// never uses them. Neither does a search inside a transaction, which never
// comes here at the current state (searchTxOverlay): it reads committed rows
// as of its snapshot, and a value a later commit moved would have the claims
// name its new holder and miss the one the snapshot holds.
func (s *entityStore) committedPlan(filter spi.Filter, opts spi.SearchOptions) (sqlPlan, error) {
	plan, err := planFor(filter, rowsAt(opts.PointInTime))
	if err != nil || opts.PointInTime != nil {
		return plan, err
	}
	l, ok := spi.PlanKeyLookup(filter, opts.UniqueKeys)
	if !ok {
		return plan, nil
	}
	ref := spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}
	cond, args := keyLookupSQL(s.tenantID, ref, l)
	plan.and(cond, args)
	return plan, nil
}

// keyLookupSQL is the condition that selects the entities holding a claim of
// l.KeyID with one of l.Signatures in tenant and ref, and its arguments.
func keyLookupSQL(tenant spi.TenantID, ref spi.ModelRef, l spi.KeyLookup) (string, []any) {
	args := []any{string(tenant), ref.EntityName, ref.ModelVersion, l.KeyID}
	for _, sig := range l.Signatures {
		args = append(args, sig)
	}
	return `entity_id IN (SELECT entity_id FROM unique_claims` +
		` WHERE tenant_id = ? AND model_name = ? AND model_version = ? AND key_id = ?` +
		` AND signature IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(l.Signatures)), ", ") + `))`, args
}

// and adds cond, which reads no document, with its arguments, as a conjunct
// of p's condition.
func (p *sqlPlan) and(cond string, args []any) {
	if p.where == "" {
		p.where = cond
	} else {
		p.where = "(" + p.where + ") AND (" + cond + ")"
	}
	p.args = append(p.args, args...)
}
