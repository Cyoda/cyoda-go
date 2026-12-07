//go:build perf

package perf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
)

// The catalog is the plugin's frequent statements, reached through the
// plugin's own methods. Each entry is one method call (or, for a write, one
// transaction as the engine runs it); the session's tracer records the SQL the
// plugin sends, which measure_test.go then times and explains. No SQL here is
// written by hand: dynamic SQL (Search's pushed-down condition, ORDER BY and
// LIMIT, the point-in-time base, grouped statistics, the scheduler's claim
// ranking) is built by the plugin's code at call time.

// entry is one catalog entry.
type entry struct {
	Name  string
	Group string
	// Write marks an entry that changes data. Its statements are explained
	// inside a transaction that is rolled back, and each repetition targets
	// another entity.
	Write bool
	Run   func(ctx context.Context, rep int) error
}

// catalogArgs are the values the entries are called with, read from the
// dataset for one tenant.
type catalogArgs struct {
	Tenant     string
	Model      spi.ModelRef
	LiveID     string    // a live entity with history, created before AsAt
	TxID       string    // the transaction of LiveID's version 2
	Ref        string    // LiveID's unique ref
	CustomerID string    // LiveID's customer
	LiveCount  int       // live entities of the model
	TopStates  []string  // the two most frequent states
	RareState  string    // a state of low frequency
	AsAt       time.Time // a point inside the history
	JobID      string    // the search job with the most results
	JobResults int
	WriteIDs   []string // live entities for update repetitions
	DeleteIDs  []string // live entities for delete repetitions
}

func resolveArgs(ctx context.Context, conn *pgx.Conn, tenant, model string, asAt time.Time, writes int) (*catalogArgs, error) {
	a := &catalogArgs{Tenant: tenant, Model: spi.ModelRef{EntityName: model, ModelVersion: "1"}, AsAt: asAt}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM entities WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted`,
		tenant, model).Scan(&a.LiveCount); err != nil {
		return nil, err
	}
	if a.LiveCount == 0 {
		return nil, fmt.Errorf("tenant %s has no live %s entities", tenant, model)
	}
	err := conn.QueryRow(ctx, `SELECT e.entity_id, v.transaction_id, e.doc->>'ref', e.doc->'customer'->>'id'
		  FROM entities e JOIN entity_versions v ON v.tenant_id = e.tenant_id AND v.entity_id = e.entity_id AND v.version = 2
		 WHERE e.tenant_id = $1 AND e.model_name = $2 AND NOT e.deleted AND e.version >= 3 AND e.creation_date < $3
		 ORDER BY e.entity_id COLLATE "C" OFFSET $4 LIMIT 1`,
		tenant, model, asAt, a.LiveCount/10).Scan(&a.LiveID, &a.TxID, &a.Ref, &a.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("pick a live entity of %s: %w", tenant, err)
	}
	rows, err := conn.Query(ctx, `SELECT doc->'_meta'->>'state' AS s FROM entities
		WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted GROUP BY s ORDER BY count(*) DESC, s`, tenant, model)
	if err != nil {
		return nil, err
	}
	var states []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return nil, err
		}
		states = append(states, s)
	}
	rows.Close()
	a.TopStates = states[:min(2, len(states))]
	a.RareState = states[min(len(states)-1, len(states)*2/3)]

	_ = conn.QueryRow(ctx, `SELECT id, result_count FROM search_jobs WHERE tenant_id = $1 ORDER BY result_count DESC LIMIT 1`,
		tenant).Scan(&a.JobID, &a.JobResults)

	ids := func(offset int) ([]string, error) {
		r, err := conn.Query(ctx, `SELECT entity_id FROM entities WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted
			ORDER BY md5(entity_id) OFFSET $3 LIMIT $4`, tenant, model, offset, writes)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		var out []string
		for r.Next() {
			var id string
			if err := r.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, r.Err()
	}
	if a.WriteIDs, err = ids(0); err != nil {
		return nil, err
	}
	if a.DeleteIDs, err = ids(writes); err != nil {
		return nil, err
	}
	return a, nil
}

// buildCatalog returns the entries for one tenant.
func buildCatalog(s func() *session, a *catalogArgs) []entry {
	tctx := func(ctx context.Context) context.Context {
		return tenantCtx(ctx, a.Tenant, "user-perf", "client-perf")
	}
	store := func(ctx context.Context) (spi.EntityStore, error) { return s().factory.EntityStore(ctx) }
	read := func(name, group string, f func(ctx context.Context, es spi.EntityStore) error) entry {
		return entry{Name: name, Group: group, Run: func(ctx context.Context, _ int) error {
			ctx = tctx(ctx)
			es, err := store(ctx)
			if err != nil {
				return err
			}
			return f(ctx, es)
		}}
	}
	asAt := a.AsAt
	customerEq, errCustomer := condition(fmt.Sprintf(
		`{"type":"simple","jsonPath":"$.customer.id","operatorType":"EQUALS","value":%q}`, a.CustomerID))
	rareAndAmount, errRare := condition(fmt.Sprintf(`{"type":"group","operator":"AND","conditions":[
		{"type":"lifecycle","field":"state","operatorType":"EQUALS","value":%q},
		{"type":"simple","jsonPath":"$.amount","operatorType":"GREATER_THAN","value":9000}]}`, a.RareState))
	refEq, errRef := condition(fmt.Sprintf(`{"type":"simple","jsonPath":"$.ref","operatorType":"EQUALS","value":%q}`, a.Ref))
	priorityGte, errPriority := condition(`{"type":"simple","jsonPath":"$.priority","operatorType":"GREATER_OR_EQUAL","value":4}`)
	if err := errors.Join(errCustomer, errRare, errRef, errPriority); err != nil {
		panic(fmt.Sprintf("catalog conditions: %v", err))
	}
	byAmount := []spi.OrderSpec{{Path: "amount", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric}}

	entries := []entry{
		read("get", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Get(ctx, a.LiveID)
			return err
		}),
		read("exists", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Exists(ctx, a.LiveID)
			return err
		}),
		read("count", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Count(ctx, a.Model, nil)
			return err
		}),
		read("count_by_state", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.CountByState(ctx, a.Model, nil, nil)
			return err
		}),
		read("count_by_state_filtered", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.CountByState(ctx, a.Model, a.TopStates, nil)
			return err
		}),
		read("page_first", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetPage(ctx, a.Model, 100, 0, nil)
			return err
		}),
		read("page_deep", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetPage(ctx, a.Model, 100, a.LiveCount/2, nil)
			return err
		}),
		read("search_customer_order_by_amount", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, customerEq, spi.SearchOptions{ModelName: a.Model.EntityName,
				ModelVersion: a.Model.ModelVersion, Limit: 100, OrderBy: byAmount})
			return err
		}),
		read("search_rare_state_and_amount", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, rareAndAmount, spi.SearchOptions{ModelName: a.Model.EntityName, ModelVersion: a.Model.ModelVersion, Limit: 1000,
				OrderBy: []spi.OrderSpec{{Path: "lastUpdateTime", Source: spi.SourceMeta, Desc: true, Kind: spi.OrderTemporal}}})
			return err
		}),
		read("search_ref", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, refEq, spi.SearchOptions{ModelName: a.Model.EntityName, ModelVersion: a.Model.ModelVersion, Limit: 10})
			return err
		}),
		read("stats_by_state", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.(spi.GroupedAggregator).GroupedAggregate(ctx, a.Model,
				[]spi.GroupExpr{{Kind: spi.GroupExprState}}, spi.Filter{}, spi.GroupedAggregationsOptions{MaxBuckets: 1000})
			return err
		}),
		read("stats_region_sum_amount", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.(spi.GroupedAggregator).GroupedAggregate(ctx, a.Model,
				[]spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}}, spi.Filter{},
				spi.GroupedAggregationsOptions{MaxBuckets: 1000,
					Aggregations: []spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}})
			return err
		}),
		// A grouped aggregate with a condition other than a presence check is
		// not pushed down (only IS NULL / IS NOT NULL leaves are exact); the
		// engine then iterates the model and aggregates in Go. This is that
		// iteration, drained.
		read("iterate_priority_gte_4", "current", func(ctx context.Context, es spi.EntityStore) error {
			it, err := es.Iterate(ctx, a.Model, priorityGte, spi.IterateOptions{})
			if err != nil {
				return err
			}
			defer func() { _ = it.Close() }()
			for it.Next() {
			}
			return it.Err()
		}),
		read("pit_count", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Count(ctx, a.Model, &asAt)
			return err
		}),
		read("pit_count_by_state", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.CountByState(ctx, a.Model, nil, &asAt)
			return err
		}),
		read("pit_page_first", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetPage(ctx, a.Model, 100, 0, &asAt)
			return err
		}),
		read("pit_search_customer", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, customerEq, spi.SearchOptions{ModelName: a.Model.EntityName,
				ModelVersion: a.Model.ModelVersion, PointInTime: &asAt, Limit: 100, OrderBy: byAmount})
			return err
		}),
		read("get_as_at", "history", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetAsAt(ctx, a.LiveID, asAt)
			return err
		}),
		read("version_metadata", "history", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetVersionMetadata(ctx, a.LiveID, spi.VersionMetadataOptions{})
			return err
		}),
		read("version_by_transaction", "history", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetVersionByTransaction(ctx, a.LiveID, a.TxID)
			return err
		}),
		{Name: "tx_update", Group: "write", Write: true, Run: func(ctx context.Context, rep int) error {
			return inTx(tctx(ctx), s(), func(ctx context.Context, es spi.EntityStore) error {
				id := a.WriteIDs[rep%len(a.WriteIDs)]
				e, err := es.Get(ctx, id)
				if err != nil {
					return err
				}
				var data map[string]any
				if err := json.Unmarshal(e.Data, &data); err != nil {
					return err
				}
				data["amount"] = float64(rep) + 0.5
				e.Data, _ = json.Marshal(data)
				e.Meta.State = a.TopStates[rep%len(a.TopStates)]
				e.Meta.TransitionForLatestSave = "to_" + e.Meta.State
				e.Meta.ChangeUser, e.Meta.ChangeUserKind = "user-perf", spi.PrincipalUser
				e.Meta.ChangeExecutor = spi.Principal{ID: "client-perf", Kind: spi.PrincipalService}
				_, err = es.Save(ctx, e)
				return err
			})
		}},
		{Name: "tx_create", Group: "write", Write: true, Run: func(ctx context.Context, rep int) error {
			return inTx(tctx(ctx), s(), func(ctx context.Context, es spi.EntityStore) error {
				src, err := es.Get(ctx, a.LiveID)
				if err != nil {
					return err
				}
				var data map[string]any
				if err := json.Unmarshal(src.Data, &data); err != nil {
					return err
				}
				id, _ := uuid.NewUUID()
				data["ref"] = "PERF-" + id.String()
				b, _ := json.Marshal(data)
				_, err = es.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{
					ID: id.String(), TenantID: spi.TenantID(a.Tenant), ModelRef: a.Model, State: a.TopStates[0],
					ChangeUser: "user-perf", ChangeUserKind: spi.PrincipalUser,
					ChangeExecutor:          spi.Principal{ID: "client-perf", Kind: spi.PrincipalService},
					TransitionForLatestSave: "loopback"}, Data: b})
				return err
			})
		}},
		{Name: "tx_delete", Group: "write", Write: true, Run: func(ctx context.Context, rep int) error {
			return inTx(tctx(ctx), s(), func(ctx context.Context, es spi.EntityStore) error {
				return es.Delete(ctx, a.DeleteIDs[rep%len(a.DeleteIDs)])
			})
		}},
		{Name: "sched_claim_due", Group: "scheduler", Write: true, Run: func(ctx context.Context, _ int) error {
			st, err := s().factory.ScheduledTaskStore(ctx)
			if err != nil {
				return err
			}
			owner := uuid.New()
			if err := st.Heartbeat(ctx, owner); err != nil {
				return err
			}
			defer func() { _ = st.RetireOwner(context.WithoutCancel(ctx), owner) }()
			if _, err := st.ClaimDue(ctx, spi.ClaimRequest{Owner: owner,
				NowMs:      time.Now().UnixMilli(), // realtime: the scheduler's claim compares due times with its wall clock
				StaleAfter: 30 * time.Second, Limit: 100, PerTenantLimit: 100}); err != nil {
				return err
			}
			_, err = st.GiveBackIdle(ctx, owner, nil)
			return err
		}},
		{Name: "sched_query_page", Group: "scheduler", Run: func(ctx context.Context, _ int) error {
			st, err := s().factory.ScheduledTaskStore(ctx)
			if err != nil {
				return err
			}
			_, err = st.Query(tctx(ctx), spi.TenantID(a.Tenant), spi.ScheduledTaskQuery{Limit: 100})
			return err
		}},
		{Name: "sched_query_model_waiting", Group: "scheduler", Run: func(ctx context.Context, _ int) error {
			st, err := s().factory.ScheduledTaskStore(ctx)
			if err != nil {
				return err
			}
			_, err = st.Query(tctx(ctx), spi.TenantID(a.Tenant), spi.ScheduledTaskQuery{
				Statuses: []spi.ScheduledTaskStatus{spi.ScheduledTaskWaiting}, ModelName: a.Model.EntityName,
				ModelVersion: 1, Limit: 100})
			return err
		}},
	}
	if a.JobID != "" {
		entries = append(entries,
			entry{Name: "search_job_results_page", Group: "search-job", Run: func(ctx context.Context, _ int) error {
				st, err := s().factory.AsyncSearchStore(ctx)
				if err != nil {
					return err
				}
				_, _, err = st.GetResultIDs(tctx(ctx), a.JobID, a.JobResults/2, 100)
				return err
			}},
			entry{Name: "search_job_get", Group: "search-job", Run: func(ctx context.Context, _ int) error {
				st, err := s().factory.AsyncSearchStore(ctx)
				if err != nil {
					return err
				}
				_, err = st.GetJob(tctx(ctx), a.JobID)
				return err
			}})
	}
	return entries
}

// profileFields is the field view the engine derives from the profile's
// model schema (spi.FieldsMapFromSchema): the declared type of each leaf a
// catalog condition names.
var profileFields = map[string]spi.FieldDescriptor{
	"$.ref":         {Path: "$.ref", Types: []spi.DataType{spi.String}},
	"$.customer.id": {Path: "$.customer.id", Types: []spi.DataType{spi.String}},
	"$.amount":      {Path: "$.amount", Types: []spi.DataType{spi.Double}},
	"$.priority":    {Path: "$.priority", Types: []spi.DataType{spi.Integer}},
	"$.region":      {Path: "$.region", Types: []spi.DataType{spi.String}},
}

// condition translates a condition in the API's wire syntax to the plugin's
// filter as the engine's search service does: predicate.ParseCondition, then
// spi.ConditionToFilter over the model's field view.
func condition(wire string) (spi.Filter, error) {
	c, err := predicate.ParseCondition([]byte(wire))
	if err != nil {
		return spi.Filter{}, err
	}
	return spi.ConditionToFilter(c, profileFields)
}

// inTx runs f in one transaction of the plugin's transaction manager and
// commits it, as the engine does for a request.
func inTx(ctx context.Context, s *session, f func(ctx context.Context, es spi.EntityStore) error) error {
	tm, err := s.factory.TransactionManager(ctx)
	if err != nil {
		return err
	}
	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		return err
	}
	es, err := s.factory.EntityStore(txCtx)
	if err != nil {
		_ = tm.Rollback(txCtx, txID)
		return err
	}
	if err := f(txCtx, es); err != nil {
		_ = tm.Rollback(txCtx, txID)
		return err
	}
	return tm.Commit(txCtx, txID)
}
