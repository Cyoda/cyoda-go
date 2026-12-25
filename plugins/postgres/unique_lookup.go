package postgres

import (
	"context"
	"slices"

	spi "github.com/cyoda/cyoda-go-spi"
)

// searchPlan is the plan of a search: the filter's (planFor), and, when its
// EQUALS leaves cover one of opts.UniqueKeys (spi.PlanKeyLookup) at the
// current state, the key lookup ANDed with it (keyLookupSQL). The filter's
// conditions stay, so the lookup changes only how rows are found: it selects a
// superset of the rows they match.
//
// A point-in-time search never uses the lookup: the claims hold the current
// committed state. written gives the ids the transaction wrote, nil outside
// one, and whether they are known; it is called only once the lookup applies,
// and a search whose transaction's writes are not known does not use it.
func (s *entityStore) searchPlan(filter spi.Filter, opts spi.SearchOptions, written func() ([]string, bool)) (sqlPlan, error) {
	plan, err := planFor(filter, statementRoot(opts.PointInTime != nil))
	if err != nil || opts.PointInTime != nil {
		return plan, err
	}
	l, ok := spi.PlanKeyLookup(filter, opts.UniqueKeys)
	if !ok {
		return plan, nil
	}
	ids, known := written()
	if !known {
		return plan, nil
	}
	counter := len(plan.args)
	b := &binder{counter: &counter}
	ref := spi.ModelRef{EntityName: opts.ModelName, ModelVersion: opts.ModelVersion}
	plan.and(keyLookupSQL(s.tenantID, ref, l, ids, b), b.args)
	return plan, nil
}

// keyLookupSQL is the condition that selects the entities holding a claim of
// l.KeyID with one of l.Signatures in tenant and ref, and the entities in
// written. Its placeholders follow b's.
//
// Inside a transaction the claims are read in its snapshot, so they agree with
// the rows it reads, but they lack its own writes, which are claimed at its
// commit: written, the ids it wrote, covers those. A row it wrote is selected
// whatever its value, and the filter's conditions decide it, so an entity it
// moved off the value or deleted is still not returned.
//
// The ids are one set, a UNION ALL under the IN, and not an OR of two
// conditions: PostgreSQL joins the entities to an IN over one subquery and
// probes them by id, but evaluates an OR of an IN on every row of the model.
func keyLookupSQL(tenant spi.TenantID, ref spi.ModelRef, l spi.KeyLookup, written []string, b *binder) string {
	ids := `SELECT entity_id FROM unique_claims` +
		` WHERE tenant_id = ` + b.bind(string(tenant)) +
		` AND model_name = ` + b.bind(ref.EntityName) +
		` AND model_version = ` + b.bind(ref.ModelVersion) +
		` AND key_id = ` + b.bind(l.KeyID) +
		` AND signature = ANY(` + b.bind(l.Signatures) + `)`
	if len(written) > 0 {
		ids += ` UNION ALL SELECT unnest(` + b.bind(written) + `::text[])`
	}
	return `entity_id IN (` + ids + `)`
}

// and adds cond, which reads no document and whose placeholders follow p's,
// as a conjunct of p's condition.
func (p *sqlPlan) and(cond string, args []any) {
	conjoin := func(where string) string {
		if where == "" {
			return cond
		}
		return "(" + where + ") AND (" + cond + ")"
	}
	p.where = conjoin(p.where)
	p.metaWhere = conjoin(p.metaWhere)
	p.args = append(p.args, args...)
}

// ownWrites is the ids the transaction on ctx wrote, in order, and whether
// they are known: nil and true outside a transaction, and false inside one
// whose writes this store does not track, where a search cannot use the
// claims.
func (s *entityStore) ownWrites(ctx context.Context) ([]string, bool) {
	tx := spi.GetTransaction(ctx)
	if tx == nil {
		return nil, true
	}
	if s.tm == nil {
		return nil, false
	}
	state, ok := s.tm.lookupTxState(tx.ID)
	if !ok {
		return nil, false
	}
	written := state.WrittenEntities()
	ids := make([]string, 0, len(written))
	for id := range written {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, true
}
