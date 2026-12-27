package postgres

// tenantParam writes the placeholder ph of a statement's tenant as an
// uncorrelated subquery, (SELECT ph::text), for the predicate
// tenant_id = tenantParam(ph).
//
// The rule. A statement that reads or changes rows of entities,
// unique_claims, scheduled_tasks or models by a key below the tenant (an
// entity id, a task id, the entities of a claim, a model reference) writes
// its tenant with tenantParam. A statement whose rows are a whole model of
// the tenant, or the whole tenant (a listing), writes the bare placeholder.
// scheduledTaskStore.Query is under the rule: it binds an entity when the
// query names one, and the same statement serves the query that does not.
// TestTenantParam_SourceFollowsTheRule checks the plugin's statements
// against the rule.
//
// Why. PostgreSQL estimates a tenant's rows from the most-common-values list
// of tenant_id. When every tenant the last ANALYZE sampled is in that list, a
// tenant that is not (a new one, or one grown since) is estimated at one row.
// entities, unique_claims and scheduled_tasks have, besides the index a
// point statement needs, indexes that lead with tenant_id and serve the
// tenant's listings, searches and scheduler scans (and an operator adds data
// indexes of that shape to entities). For such a tenant they all look as
// cheap as the point index, and a plan through one of them reads every row
// of the tenant. A statement that joins models from a list of model
// references can likewise be planned to read every model of the tenant. The
// planner estimates a subquery's value as any unknown value, from the number
// of distinct tenants, so an index bound by the tenant alone is estimated at
// a tenant's share of the table and the point index wins; with one tenant
// the estimate is the same as for the bare placeholder. A listing keeps the
// bare placeholder: its plan depends on how many rows the tenant really has,
// which the statistics give for a sampled tenant, and the model's index
// bounds it for an unsampled one.
//
// Every other table needs neither: each index that leads with tenant_id
// there has the same column after it, so a statement that binds the tenant
// and that column has one path (TestTenantParam_OtherTablesHaveOneTenantPath),
// and the point keys of entity_versions and sm_audit_events lead with
// entity_id or transaction_id. The statements are still filtered by the
// tenant either way; row-level security is unchanged.
func tenantParam(ph string) string {
	return "(SELECT " + ph + "::text)"
}
