//go:build perf

package perf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
// LIMIT, the two parts of a read at an instant, grouped statistics, the scheduler's claim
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
	// Remint returns, for the last call of a create, the identities the call
	// minted (old value to a fresh one): the entity id, the transaction id
	// and the unique-key values. The replay runs after the call committed
	// them, and would otherwise meet them. An update or a delete has no
	// Remint: it targets the entity the call changed, and the committed
	// version rows carry the call's transaction id, so the commit stamp's
	// statements meet the rows they met in the call.
	Remint func() (map[string]string, error)
	// ConflictArm lists the statements (by their leading SQL) whose ON
	// CONFLICT arm the call itself takes, so a replay that takes it is not
	// flagged: an update's entities upsert.
	ConflictArm []string
	// ReplayCaveat marks every plan of the entry: its replay does not meet
	// the rows the call met (a delete's replay meets the entity the call
	// deleted), so the client time is its measurement.
	ReplayCaveat string
}

// takesConflictArm reports whether the call takes sql's ON CONFLICT arm.
func (e entry) takesConflictArm(sql string) bool {
	t := strings.Join(strings.Fields(sql), " ")
	for _, p := range e.ConflictArm {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// newTimeUUID is a fresh version-1 UUID, as the plugin's id generators make.
func newTimeUUID() (string, error) {
	id, err := uuid.NewUUID()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

// catalogArgs are the values the entries are called with, read from the
// dataset for one tenant.
type catalogArgs struct {
	Tenant     string
	Model      spi.ModelRef
	LiveID     string    // a live entity with history, not deleted at AsAt
	TxID       string    // the transaction of LiveID's version 2, a save
	Ref        string    // LiveID's unique ref
	CustomerID string    // LiveID's customer
	LiveCount  int       // live entities of the model
	TopStates  []string  // the two most frequent states
	RareState  string    // a state of low frequency
	AsAt       time.Time // a point inside the history
	// OldAt is an old instant: the 5th percentile of last_modified over all the
	// model's entities, those created later included. Most of the entities that
	// existed then have changed since: about 89% in the generated history.
	OldAt time.Time
	// RecentAt is a recent instant: the 99th percentile, so 1% of the model's
	// entities have changed since.
	RecentAt      time.Time
	OldCustomerID string // the customer of an entity at OldAt
	JobID         string // the search job with the most results
	JobResults    int
	// Live entities for update and delete repetitions. LiveID is in neither:
	// other entries read it.
	WriteIDs  []string
	DeleteIDs []string
	// UniqueKeys are the model's unique keys: a replayed create claims a
	// fresh value of each.
	UniqueKeys []spi.UniqueKey
	// SchedNowMs is the instant the dataset's scheduled tasks were armed at
	// (their due times are spread around it): the claim asks for the tasks
	// due then.
	SchedNowMs int64
}

func resolveArgs(ctx context.Context, conn *pgx.Conn, tenant string, m modelSpec, asAt time.Time, writes int) (*catalogArgs, error) {
	model := m.Name
	a := &catalogArgs{Tenant: tenant, Model: spi.ModelRef{EntityName: model, ModelVersion: "1"}, AsAt: asAt, UniqueKeys: uniqueKeys(m)}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM entities WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted`,
		tenant, model).Scan(&a.LiveCount); err != nil {
		return nil, err
	}
	if a.LiveCount == 0 {
		return nil, fmt.Errorf("tenant %s has no live %s entities", tenant, model)
	}
	// The as-at read sees the version the store's own rule picks (the latest
	// by valid_time, then transaction_time, then version, at or before the
	// instant) and answers not-found when that is a deletion: the pick is an
	// entity whose version then is not one. Its customer is read there, so the
	// point-in-time search for it finds it; the generator writes customer.id
	// into every version's document (gensql_test.go, perf_harness.domain), so
	// requiring it excludes nothing. The pick is the entry a tenth into the
	// qualifying set, counted over that set itself.
	err := conn.QueryRow(ctx, `SELECT entity_id, transaction_id, ref, customer FROM (
		  SELECT e.entity_id, v.transaction_id, e.doc->>'ref' AS ref, at.doc->'customer'->>'id' AS customer,
		         row_number() OVER (ORDER BY e.entity_id COLLATE "C") AS rn, count(*) OVER () AS cnt
		    FROM entities e JOIN entity_versions v ON v.tenant_id = e.tenant_id AND v.entity_id = e.entity_id AND v.version = 2
		         AND v.change_type <> 'DELETED'
		    JOIN LATERAL (SELECT a.change_type, a.doc FROM entity_versions a
		                   WHERE a.tenant_id = e.tenant_id AND a.entity_id = e.entity_id AND a.valid_time <= $3
		                   ORDER BY a.valid_time DESC, a.transaction_time DESC, a.version DESC LIMIT 1) at
		         ON at.change_type <> 'DELETED' AND at.doc->'customer'->>'id' IS NOT NULL
		   WHERE e.tenant_id = $1 AND e.model_name = $2 AND NOT e.deleted AND e.version >= 3) q
		 WHERE rn = cnt / 10 + 1`,
		tenant, model, asAt).Scan(&a.LiveID, &a.TxID, &a.Ref, &a.CustomerID)
	if err != nil {
		return nil, fmt.Errorf("pick a live entity of %s: %w", tenant, err)
	}
	if err := conn.QueryRow(ctx, `SELECT percentile_disc(0.05) WITHIN GROUP (ORDER BY last_modified),
		       percentile_disc(0.99) WITHIN GROUP (ORDER BY last_modified) FROM entities
		WHERE tenant_id = $1 AND model_name = $2`, tenant, model).Scan(&a.OldAt, &a.RecentAt); err != nil {
		return nil, fmt.Errorf("old and recent instants of %s: %w", tenant, err)
	}
	if err := conn.QueryRow(ctx, `SELECT at.doc->'customer'->>'id'
		    FROM entities e
		    JOIN LATERAL (SELECT a.doc FROM entity_versions a
		                   WHERE a.tenant_id = e.tenant_id AND a.entity_id = e.entity_id AND a.valid_time <= $3
		                   ORDER BY a.valid_time DESC LIMIT 1) at ON at.doc IS NOT NULL
		   WHERE e.tenant_id = $1 AND e.model_name = $2 AND e.creation_date <= $3
		   ORDER BY e.entity_id COLLATE "C" LIMIT 1`, tenant, model, a.OldAt).Scan(&a.OldCustomerID); err != nil {
		return nil, fmt.Errorf("pick a customer of %s at the old instant: %w", tenant, err)
	}
	rows, err := conn.Query(ctx, `SELECT state AS s FROM entities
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
			AND entity_id <> $5 ORDER BY md5(entity_id) OFFSET $3 LIMIT $4`, tenant, model, offset, writes, a.LiveID)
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

// searchOptions are the options a search of the catalog's model is run with,
// as the search service builds them: the model's unique keys go with every
// search, a point-in-time one included.
func searchOptions(a *catalogArgs, limit int, order []spi.OrderSpec, pit *time.Time) spi.SearchOptions {
	o := spi.SearchOptions{ModelName: a.Model.EntityName, ModelVersion: a.Model.ModelVersion,
		PointInTime: pit, Limit: limit, OrderBy: order, UniqueKeys: a.UniqueKeys}
	return o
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
	asAt, oldAt, recentAt := a.AsAt, a.OldAt, a.RecentAt
	customerEq, errCustomer := condition(fmt.Sprintf(
		`{"type":"simple","jsonPath":"$.customer.id","operatorType":"EQUALS","value":%q}`, a.CustomerID))
	oldCustomerEq, errOldCustomer := condition(fmt.Sprintf(
		`{"type":"simple","jsonPath":"$.customer.id","operatorType":"EQUALS","value":%q}`, a.OldCustomerID))
	rareAndAmount, errRare := condition(fmt.Sprintf(`{"type":"group","operator":"AND","conditions":[
		{"type":"lifecycle","field":"state","operatorType":"EQUALS","value":%q},
		{"type":"simple","jsonPath":"$.amount","operatorType":"GREATER_THAN","value":9000}]}`, a.RareState))
	refEq, errRef := condition(fmt.Sprintf(`{"type":"simple","jsonPath":"$.ref","operatorType":"EQUALS","value":%q}`, a.Ref))
	priorityGte, errPriority := condition(`{"type":"simple","jsonPath":"$.priority","operatorType":"GREATER_OR_EQUAL","value":4}`)
	// A date range and a text range that each match about 1% of the live
	// entities (7 of the 730 days dueDate spans; 50 of the 5,000 customers).
	// Their limit is above the matches, so a scan no index serves reads every
	// live entity: the two differ in the reading each row is tested by, the
	// date key or the stored text.
	dueRange, errDue := condition(`{"type":"simple","jsonPath":"$.dueDate","operatorType":"BETWEEN_INCLUSIVE","value":["2026-03-01","2026-03-07"]}`)
	customerRange, errCustomerRange := condition(`{"type":"simple","jsonPath":"$.customer.id","operatorType":"BETWEEN_INCLUSIVE","value":["C-004950","C-004999"]}`)
	if err := errors.Join(errCustomer, errOldCustomer, errRare, errRef, errPriority, errDue, errCustomerRange); err != nil {
		panic(fmt.Sprintf("catalog conditions: %v", err))
	}
	byAmount := []spi.OrderSpec{{Path: "amount", Source: spi.SourceData, Desc: true, Kind: spi.OrderNumeric}}
	byDue := func(desc bool) []spi.OrderSpec {
		return []spi.OrderSpec{{Path: "dueDate", Source: spi.SourceData, Desc: desc, Kind: spi.OrderTemporal, Type: spi.LocalDate}}
	}
	regionSumAmount := []spi.GroupExpr{{Kind: spi.GroupExprDataPath, Path: "region"}}
	sumAmount := spi.GroupedAggregationsOptions{MaxBuckets: 1000,
		Aggregations: []spi.AggregateExpr{{Op: spi.AggSum, Field: "amount", Alias: "total"}}}
	// What the last tx_create call minted, for its Remint.
	var created createdEntity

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
			_, err := es.Search(ctx, customerEq, searchOptions(a, 100, byAmount, nil))
			return err
		}),
		read("search_rare_state_and_amount", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, rareAndAmount, searchOptions(a, 1000,
				[]spi.OrderSpec{{Path: "lastUpdateTime", Source: spi.SourceMeta, Desc: true, Kind: spi.OrderTemporal}}, nil))
			return err
		}),
		read("search_ref", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, refEq, searchOptions(a, 10, nil, nil))
			return err
		}),
		read("search_customer_range", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, customerRange, searchOptions(a, 1000, nil, nil))
			return err
		}),
		read("search_due_range", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, dueRange, searchOptions(a, 1000, nil, nil))
			return err
		}),
		// A search fails when more entities match than its limit, so a sort
		// is measured over the matches of a condition: the date range, sorted
		// by the date in each direction. An index can serve the range, not the
		// sort.
		read("search_due_range_order_asc", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, dueRange, searchOptions(a, 1000, byDue(false), nil))
			return err
		}),
		read("search_due_range_order_desc", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, dueRange, searchOptions(a, 1000, byDue(true), nil))
			return err
		}),
		read("stats_by_state", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.(spi.GroupedAggregator).GroupedAggregate(ctx, a.Model,
				[]spi.GroupExpr{{Kind: spi.GroupExprState}}, spi.Filter{}, spi.GroupedAggregationsOptions{MaxBuckets: 1000})
			return err
		}),
		read("stats_region_sum_amount", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.(spi.GroupedAggregator).GroupedAggregate(ctx, a.Model, regionSumAmount, spi.Filter{}, sumAmount)
			return err
		}),
		// A conditioned grouped aggregate, grouped natively: the plugin has an
		// exact SQL form of the numeric condition. A store that declined it
		// (spi.ErrAggregationNotPushdownable) would fail the entry.
		read("stats_region_sum_amount_priority_gte_4", "current", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.(spi.GroupedAggregator).GroupedAggregate(ctx, a.Model, regionSumAmount, priorityGte, sumAmount)
			return err
		}),
		// The iteration a conditioned grouped aggregate falls back to when the
		// store has no exact SQL form of the condition, drained.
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
			_, err := es.Search(ctx, customerEq, searchOptions(a, 100, byAmount, &asAt))
			return err
		}),
		read("pit_recent_count", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Count(ctx, a.Model, &recentAt)
			return err
		}),
		read("pit_recent_count_by_state", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.CountByState(ctx, a.Model, nil, &recentAt)
			return err
		}),
		read("pit_old_count", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Count(ctx, a.Model, &oldAt)
			return err
		}),
		read("pit_old_count_by_state", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.CountByState(ctx, a.Model, nil, &oldAt)
			return err
		}),
		read("pit_old_page_first", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.GetPage(ctx, a.Model, 100, 0, &oldAt)
			return err
		}),
		read("pit_old_search_customer", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			_, err := es.Search(ctx, oldCustomerEq, searchOptions(a, 100, byAmount, &oldAt))
			return err
		}),
		// Statistics by a data field read the document of every entity at the
		// instant.
		read("pit_old_stats_region_sum_amount", "point-in-time", func(ctx context.Context, es spi.EntityStore) error {
			at := sumAmount
			at.PointInTime = &oldAt
			_, err := es.(spi.GroupedAggregator).GroupedAggregate(ctx, a.Model, regionSumAmount, spi.Filter{}, at)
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
		{Name: "tx_update", Group: "write", Write: true, ConflictArm: []string{"INSERT INTO entities "},
			Run: func(ctx context.Context, rep int) error {
				_, err := inTx(tctx(ctx), s(), func(ctx context.Context, es spi.EntityStore) error {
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
				return err
			}},
		{Name: "tx_create", Group: "write", Write: true,
			Remint: func() (map[string]string, error) { return remintCreate(created, a.UniqueKeys) },
			Run: func(ctx context.Context, rep int) error {
				var c createdEntity
				var err error
				if c.id, err = newTimeUUID(); err != nil {
					return err
				}
				c.tx, err = inTx(tctx(ctx), s(), func(ctx context.Context, es spi.EntityStore) error {
					src, err := es.Get(ctx, a.LiveID)
					if err != nil {
						return err
					}
					var data map[string]any
					if err := json.Unmarshal(src.Data, &data); err != nil {
						return err
					}
					data["ref"] = createdRef(c.id)
					b, _ := json.Marshal(data)
					_, err = es.Save(ctx, &spi.Entity{Meta: spi.EntityMeta{
						ID: c.id, TenantID: spi.TenantID(a.Tenant), ModelRef: a.Model, State: a.TopStates[0],
						ChangeUser: "user-perf", ChangeUserKind: spi.PrincipalUser,
						ChangeExecutor:          spi.Principal{ID: "client-perf", Kind: spi.PrincipalService},
						TransitionForLatestSave: "loopback"}, Data: b})
					return err
				})
				created = c
				return err
			}},
		{Name: "tx_delete", Group: "write", Write: true,
			ReplayCaveat: "replay meets the entity the call deleted; use client ms",
			Run: func(ctx context.Context, rep int) error {
				_, err := inTx(tctx(ctx), s(), func(ctx context.Context, es spi.EntityStore) error {
					return es.Delete(ctx, a.DeleteIDs[rep%len(a.DeleteIDs)])
				})
				return err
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
				NowMs:      a.SchedNowMs,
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
	"$.dueDate":     {Path: "$.dueDate", Types: []spi.DataType{spi.LocalDate}},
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
// commits it, as the engine does for a request. It returns the transaction's
// id.
func inTx(ctx context.Context, s *session, f func(ctx context.Context, es spi.EntityStore) error) (string, error) {
	tm, err := s.factory.TransactionManager(ctx)
	if err != nil {
		return "", err
	}
	txID, txCtx, err := tm.Begin(ctx)
	if err != nil {
		return "", err
	}
	es, err := s.factory.EntityStore(txCtx)
	if err != nil {
		_ = tm.Rollback(txCtx, txID)
		return txID, err
	}
	if err := f(txCtx, es); err != nil {
		_ = tm.Rollback(txCtx, txID)
		return txID, err
	}
	return txID, tm.Commit(txCtx, txID)
}

// createdEntity is what a create call minted: the entity id and the
// transaction id.
type createdEntity struct{ id, tx string }

// createdRef is the unique ref of an entity the create entry makes.
func createdRef(id string) string { return "PERF-" + id }

// remintCreate maps a create's entity id, transaction id and unique-key
// values (computed as a committing save does, from the ref) to fresh ones, so
// the replay inserts a new entity as the call did.
func remintCreate(c createdEntity, keys []spi.UniqueKey) (map[string]string, error) {
	if c.id == "" || c.tx == "" {
		return nil, errors.New("the call recorded no entity or transaction id")
	}
	freshTx, err := newTimeUUID()
	if err != nil {
		return nil, err
	}
	fresh, err := newTimeUUID()
	if err != nil {
		return nil, err
	}
	subs := map[string]string{c.tx: freshTx, c.id: fresh}
	claim := func(id string) ([]spi.UniqueClaim, error) {
		b, _ := json.Marshal(map[string]string{"ref": createdRef(id)})
		return spi.ComputeClaims(keys, b)
	}
	old, err := claim(c.id)
	if err != nil {
		return nil, err
	}
	now, err := claim(fresh)
	if err != nil {
		return nil, err
	}
	for i := range old {
		subs[old[i].Signature] = now[i].Signature
	}
	return subs, nil
}
