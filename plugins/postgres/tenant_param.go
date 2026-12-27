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
// with two exceptions, which write tenantParam: a listing whose rows are the
// model's entities changed since an instant, read from entities (pitChanged),
// and a page of the model, now or at an instant (getPageCurrentQuery,
// getPageAtQuery).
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
// the same as for the bare placeholder. A listing keeps the bare
// placeholder: its plan depends on how many rows the tenant really has,
// which the statistics give for a sampled tenant, and the model's index
// bounds it for an unsampled one. The entities changed since an instant can be
// few in a large model, and an index bounds them; with the bare placeholder an
// unsampled tenant's are planned through an index that reads all its rows. A
// page stops after its rows only when it walks the index in id order; with the
// bare placeholder an unsampled tenant's page is planned through another index
// of the tenant or the model, which reads all rows and sorts them.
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
