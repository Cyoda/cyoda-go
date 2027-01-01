-- Operator indexes over the fields the catalog's conditions read,
-- in the documented form: the shipped prefix (tenant_id, model_name,
-- model_version), then the expression the plugin's SQL reads, and no
-- predicate. Either index on the due date can serve the condition on it; a
-- search's sort reads neither in order.
CREATE INDEX perf_customer_id ON entities (tenant_id, model_name, model_version, ((doc->'customer'->>'id') COLLATE "C"));
CREATE INDEX perf_priority ON entities (tenant_id, model_name, model_version, cyoda_jsonb_numeric(doc->'priority'));
CREATE INDEX perf_due ON entities (tenant_id, model_name, model_version, cyoda_date_key(doc->'dueDate', 'LOCAL_DATE'));
CREATE INDEX perf_due_desc ON entities (tenant_id, model_name, model_version, cyoda_date_key(doc->'dueDate', 'LOCAL_DATE') DESC NULLS LAST);
