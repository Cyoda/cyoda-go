package postgres

// tenantParam writes the placeholder ph of a statement's tenant as an
// uncorrelated subquery, (SELECT ph::text), for the predicate
// tenant_id = tenantParam(ph).
//
// The rule. A statement that reads or changes rows of entities,
// unique_claims, scheduled_tasks or models by a key below the tenant (an
// entity id, a task id, the entities of a claim, a model reference) writes
// its tenant with tenantParam. A statement whose rows are a whole model of
// the tenant, or the whole tenant (a listing), writes the bare placeholder,
// with three exceptions, which write tenantParam:
//   - the model's entities changed since an instant, read from entities
//     (pitChanged);
//   - a page of the model, now or at an instant (getPageCurrentQuery,
//     getPageAtQuery);
//   - a listing whose filter lists states (countByStateCurrentFilteredQuery,
//     listsStates).
//
// scheduledTaskStore.Query is under the rule: it binds an entity when the
// query names one, and the same statement serves the query that does not.
// TestTenantParam_SourceFollowsTheRule checks the rule on the statements the
// source spells (a statement that binds an entity, a task or a unique key, or
// a model's row, with the tenant as a bare placeholder or a bound value), and
// on the statements of a search by unique key as the plugin builds them.
//
// Why. PostgreSQL estimates a tenant's rows from the most-common-values list
// of tenant_id. When every tenant the last ANALYZE sampled is in that list, a
// tenant that is not (a new one, or one grown since) is estimated at one row.
// entities, unique_claims and scheduled_tasks have, besides the index a
// point statement needs, indexes that lead with tenant_id and serve the
// tenant's listings, searches and scheduler scans (and an operator adds data
// indexes of that shape to entities). For such a tenant they all look as
// cheap as the point index, and a plan through one of them reads every row
// of the tenant. The estimate also misorders joins, with no index tie: a
// statement that joins models from a list of model references was planned
// with the tenant's models as the outer side, reading every model of the
// tenant to find the few listed. So a statement that joins a tenant's table
// from a list of keys writes its tenant with tenantParam too, whatever the
// table's indexes. The source check cannot see a join's order: this part of
// the rule rests on review and on the plan test.
//
// The planner estimates a subquery's value as any unknown value, from the
// number of distinct tenants, so an index bound by the tenant alone is
// estimated at a tenant's share of the table and the point index wins, and a
// list of keys is the smaller side of a join; with one tenant the estimate is
// the same as for the bare placeholder.
//
// Listings. For a tenant estimated at one row, a listing of its live entities
// is planned through entities_state_idx: it binds the tenant and the model and
// holds live entities only, so it is the cheapest of the indexes that tie. The
// tenant's other models and the model's deleted entities are not read. With
// tenantParam the planner can prefer an index that holds deleted entities, as
// it does for a sampled tenant, and for a large tenant beside many small ones
// it reads the heap row by row where the tenant's statistics give a bitmap
// scan. So a listing keeps the bare placeholder. The exceptions:
//   - A list of states is one search of entities_state_idx per state. That
//     makes it dearer than the others by one search, and with the bare
//     placeholder the listing reads the whole tenant through the primary key,
//     or the whole model through an operator's index.
//   - The entities changed since an instant can be few in a large model, and
//     idx_entities_model_modified bounds them.
//   - A page stops after its rows only when it walks
//     idx_entities_model_entity_id in id order. The walk passes over deleted
//     entities until the page is full, so for a tenant missing from the
//     statistics a page of a model with few live and many deleted entities
//     reads most of the model, where entities_state_idx would have given the
//     live ones.
//
// Every other table needs the form only for such a join: each index that
// leads with tenant_id there has the same column after it, so a statement
// that binds the tenant and that column has one path
// (TestTenantParam_OtherTablesHaveOneTenantPath), and the point keys of
// entity_versions and sm_audit_events lead with entity_id or transaction_id.
// One statement joins them from a list of keys under a bare tenant: a read at
// an instant takes the versions its rows of entity_periods name
// (pitPeriodVersions), and either index it can use for that finds one version.
// The statements are still filtered by the tenant either way;
// row-level security is unchanged.
func tenantParam(ph string) string {
	return "(SELECT " + ph + "::text)"
}
