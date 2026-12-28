//go:build perf

package perf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	spi "github.com/cyoda/cyoda-go-spi"
)

// logf is the harness's progress log (t.Logf in a test).
type logf func(format string, args ...any)

// genParams are the plan parameters shared by every tenant of a load.
type genParams struct {
	Seed          int64
	Mean          float64
	Del, Rec      float64
	ZipfS         float64
	T0us, T1us    int64
	ChunkEntities int
}

func paramsFrom(c Config, t1 time.Time) genParams {
	t0 := t1.AddDate(0, 0, -c.TimelineDays)
	return genParams{Seed: c.Seed, Mean: c.VersionsMean, Del: c.DeleteRate, Rec: c.RecreateRate,
		ZipfS: c.ZipfS, T0us: t0.UnixMicro(), T1us: t1.UnixMicro(), ChunkEntities: 20000}
}

// structSeed is the structure seed of a tenant: tenants differ in documents
// and histories, as real tenants do.
func structSeed(seed int64, tenant string) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d/%s", seed, tenant)
	return int64(h.Sum64() & math.MaxInt64)
}

// installHarness creates the perf_harness schema.
func installHarness(ctx context.Context, conn *pgx.Conn) error {
	if _, err := conn.Exec(ctx, harnessSchemaSQL); err != nil {
		return fmt.Errorf("install perf_harness schema: %w", err)
	}
	return nil
}

// planTenant materialises the plan of n entities per model of tenant into
// perf_harness.plan_rows, with the given structure seed.
func planTenant(ctx context.Context, conn *pgx.Conn, tenant string, seed int64, models []modelSpec, n int, p genParams) error {
	for mi, m := range models {
		states := stateNames(m)
		thr := zipfThresholds(m.States, p.ZipfS)
		for from := 0; from < n; from += p.ChunkEntities {
			to := min(from+p.ChunkEntities, n)
			if _, err := conn.Exec(ctx, planInsertSQL, seed, tenant, mi, m.Name, states, thr,
				p.Mean, p.Del, p.Rec, from, to, p.T0us, p.T1us, m.Prefix); err != nil {
				return fmt.Errorf("plan %s/%s [%d,%d): %w", tenant, m.Name, from, to, err)
			}
		}
	}
	return nil
}

// loadFromPlan inserts the entities and entity_versions rows of tenants from
// perf_harness.plan_rows, each table in commit-stamp order, in time slices,
// and then their entity_periods rows, where the schema has that table.
func loadFromPlan(ctx context.Context, conn *pgx.Conn, tenants []string, log logf) error {
	var lo, hi, rows int64
	if err := conn.QueryRow(ctx, `SELECT coalesce(min(stamp_us),0), coalesce(max(stamp_us),0), count(*)
		FROM perf_harness.plan_rows WHERE tenant_id = ANY($1)`, tenants).Scan(&lo, &hi, &rows); err != nil {
		return fmt.Errorf("plan bounds: %w", err)
	}
	if rows == 0 {
		return errors.New("plan is empty")
	}
	slices := max(1, int((rows+39999)/40000))
	width := (hi - lo + 1 + int64(slices) - 1) / int64(slices)
	for _, step := range []struct{ name, sql string }{{"entities", insertEntitiesSQL}, {"entity_versions", insertVersionsSQL}} {
		start := time.Now() // realtime: progress report
		for s := 0; s < slices; s++ {
			a := lo + int64(s)*width
			b := a + width
			if s == slices-1 {
				b = hi + 1
			}
			if _, err := conn.Exec(ctx, step.sql, a, b, tenants); err != nil {
				return fmt.Errorf("load %s slice %d: %w", step.name, s, err)
			}
			if log != nil && (s+1)%10 == 0 {
				log("  %s: slice %d/%d (%s)", step.name, s+1, slices, time.Since(start).Round(time.Second)) // realtime: progress report
			}
		}
		if log != nil {
			log("  %s loaded in %s", step.name, time.Since(start).Round(time.Second)) // realtime: progress report
		}
	}
	periods, err := hasPeriodTable(ctx, conn)
	if err != nil || !periods {
		return err
	}
	start := time.Now() // realtime: progress report
	if _, err := conn.Exec(ctx, insertPeriodsSQL, tenants); err != nil {
		return fmt.Errorf("fill entity_periods: %w", err)
	}
	if log != nil {
		log("  entity_periods filled in %s", time.Since(start).Round(time.Second)) // realtime: progress report
	}
	return nil
}

// uniqueKeys is the unique-key declaration of a model.
func uniqueKeys(m modelSpec) []spi.UniqueKey {
	if !m.Unique {
		return nil
	}
	fields := []string{"$.ref"}
	// The key records, per field, the date and time types the model's schema
	// declares there when the key is defined (the server's RecordUniqueKeys,
	// which this module cannot import): profileFields is that schema's field
	// view.
	dates := make([]spi.DateTypeSet, len(fields))
	for i, f := range fields {
		dates[i] = spi.NewDateTypeSet(profileFields[f].Types...)
	}
	return []spi.UniqueKey{{ID: "ref", Fields: fields, DateTypes: dates}}
}

// saveModels registers the models of tenant through the plugin's model store.
func saveModels(ctx context.Context, s *session, tenant string, models []modelSpec) error {
	tctx := tenantCtx(ctx, tenant, "user-admin", "client-admin")
	ms, err := s.factory.ModelStore(tctx)
	if err != nil {
		return err
	}
	for _, m := range models {
		if err := ms.Save(tctx, &spi.ModelDescriptor{
			Ref:        spi.ModelRef{EntityName: m.Name, ModelVersion: "1"},
			State:      spi.ModelLocked,
			UpdateDate: time.Now(), // realtime: model descriptor update date, not part of any measured statement
			Schema:     json.RawMessage(`{}`),
			UniqueKeys: uniqueKeys(m),
		}); err != nil {
			return fmt.Errorf("save model %s/%s: %w", tenant, m.Name, err)
		}
	}
	return nil
}

// loadClaims writes the unique_claims rows of the bulk-loaded live entities
// of tenant: the claims spi.ComputeClaims derives from each document, which is
// what a committing save stores (commit_claims.go).
func loadClaims(ctx context.Context, conn *pgx.Conn, tenant string, models []modelSpec) error {
	for _, m := range models {
		keys := uniqueKeys(m)
		if len(keys) == 0 {
			continue
		}
		rows, err := conn.Query(ctx, `SELECT entity_id, doc::text FROM entities
			WHERE tenant_id = $1 AND model_name = $2 AND model_version = '1' AND NOT deleted
			ORDER BY last_modified`, tenant, m.Name)
		if err != nil {
			return err
		}
		var data [][]any
		for rows.Next() {
			var id, doc string
			if err := rows.Scan(&id, &doc); err != nil {
				rows.Close()
				return err
			}
			claims, err := spi.ComputeClaims(keys, []byte(doc))
			if err != nil {
				rows.Close()
				return fmt.Errorf("claims of %s: %w", id, err)
			}
			for _, c := range claims {
				data = append(data, []any{tenant, m.Name, "1", c.KeyID, c.Signature, id})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := conn.CopyFrom(ctx, pgx.Identifier{"unique_claims"}, claimColumns, pgx.CopyFromRows(data)); err != nil {
			return fmt.Errorf("copy claims: %w", err)
		}
	}
	return nil
}

// planVersion is one plan row the API writer replays.
type planVersion struct {
	EntityID, Model, Op, State, Transition, User, Executor string
	K                                                      int
	Data                                                   []byte
}

// writePlanViaAPI writes tenant's plan through the plugin's API — one
// transaction per version, Save or Delete, as the engine commits them — with
// `workers` entities in flight. It is the reference the shape check compares
// the bulk generator against.
func writePlanViaAPI(ctx context.Context, s *session, conn *pgx.Conn, tenant string, workers int) error {
	rows, err := conn.Query(ctx, `SELECT p.entity_id, p.model_name, p.op, p.state, p.transition, p.change_user,
			p.executor_id, p.k,
			CASE WHEN p.op = 'S' THEN perf_harness.domain(p.struct_seed, p.model_idx, p.i, p.data_k, p.size, p.prefix)::text END
		  FROM perf_harness.plan_rows p WHERE p.tenant_id = $1 ORDER BY p.model_name, p.i, p.k`, tenant)
	if err != nil {
		return err
	}
	var entities [][]planVersion
	var last string
	for rows.Next() {
		var v planVersion
		var data *string
		if err := rows.Scan(&v.EntityID, &v.Model, &v.Op, &v.State, &v.Transition, &v.User, &v.Executor, &v.K, &data); err != nil {
			rows.Close()
			return err
		}
		if data != nil {
			v.Data = []byte(*data)
		}
		if v.EntityID != last {
			entities = append(entities, nil)
			last = v.EntityID
		}
		entities[len(entities)-1] = append(entities[len(entities)-1], v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	work := make(chan []planVersion)
	errc := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for versions := range work {
				for _, v := range versions {
					if err := writeVersionViaAPI(ctx, s, tenant, v); err != nil {
						errc <- fmt.Errorf("entity %s v%d: %w", v.EntityID, v.K, err)
						return
					}
				}
			}
		}()
	}
	var firstErr error
loop:
	for _, e := range entities {
		select {
		case work <- e:
		case firstErr = <-errc:
			break loop
		}
	}
	close(work)
	wg.Wait()
	if firstErr == nil {
		select {
		case firstErr = <-errc:
		default:
		}
	}
	return firstErr
}

func writeVersionViaAPI(ctx context.Context, s *session, tenant string, v planVersion) error {
	tctx := tenantCtx(ctx, tenant, v.User, v.Executor)
	tm, err := s.factory.TransactionManager(tctx)
	if err != nil {
		return err
	}
	txID, txCtx, err := tm.Begin(tctx)
	if err != nil {
		return err
	}
	es, err := s.factory.EntityStore(txCtx)
	if err != nil {
		_ = tm.Rollback(txCtx, txID)
		return err
	}
	if v.Op == "D" {
		err = es.Delete(txCtx, v.EntityID)
	} else {
		_, err = es.Save(txCtx, &spi.Entity{
			Meta: spi.EntityMeta{
				ID:                      v.EntityID,
				TenantID:                spi.TenantID(tenant),
				ModelRef:                spi.ModelRef{EntityName: v.Model, ModelVersion: "1"},
				State:                   v.State,
				ChangeUser:              v.User,
				ChangeUserKind:          spi.PrincipalUser,
				ChangeExecutor:          spi.Principal{ID: v.Executor, Kind: spi.PrincipalService},
				TransitionForLatestSave: v.Transition,
			},
			Data: v.Data,
		})
	}
	if err != nil {
		_ = tm.Rollback(txCtx, txID)
		return err
	}
	return tm.Commit(txCtx, txID)
}

// armScheduledTasks arms one WAITING scheduled task, through the plugin's
// scheduled-task store, for a share of tenant's live entities, armed at
// armedAtMs (the dataset's generation instant). Due times are spread from a
// day before it to thirty days after, so a few percent are due at it; the
// catalog's claim asks for the tasks due at that instant.
func armScheduledTasks(ctx context.Context, s *session, conn *pgx.Conn, tenant string, rate float64, seed int64, armedAtMs int64) (int, error) {
	if rate <= 0 {
		return 0, nil
	}
	rows, err := conn.Query(ctx, `SELECT entity_id, model_name, state FROM entities
		WHERE tenant_id = $1 AND NOT deleted
		  AND perf_harness.u($2, 7, hashtext(entity_id), 1) < $3`, tenant, seed, rate)
	if err != nil {
		return 0, err
	}
	type target struct{ id, model, state string }
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.model, &t.state); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	store, err := s.factory.ScheduledTaskStore(ctx)
	if err != nil {
		return 0, err
	}
	now := armedAtMs
	tctx := tenantCtx(ctx, tenant, "user-sched", "client-sched")
	for i, t := range targets {
		due := now - 86_400_000 + int64(float64(31*86_400_000)*frac(seed, int64(i)))
		if _, err := store.ReconcileForEntity(tctx, spi.ReconcileRequest{
			TenantID: spi.TenantID(tenant), EntityID: t.id, CurrentState: t.state,
			Arm: []spi.ScheduledTask{{
				ID:   "sched-" + t.id + "-timeout",
				Type: spi.ScheduledTaskFireTransition, ScheduledTime: due,
				EntityID: t.id, ModelName: t.model, ModelVersion: 1,
				Transition: "timeout", SourceState: t.state, ArmedAt: now,
				ArmedBy: spi.Principal{ID: "user-sched", Kind: spi.PrincipalUser},
			}},
		}); err != nil {
			return i, fmt.Errorf("arm task for %s: %w", t.id, err)
		}
	}
	return len(targets), nil
}

// frac is a deterministic uniform [0,1) for the Go side of the generator:
// the splitmix64 finalizer of seed and i. (FNV of their decimal text, used
// before, barely moves its high bits between neighbouring i.)
func frac(seed, i int64) float64 {
	x := uint64(seed)*0x9e3779b97f4a7c15 + uint64(i)
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return float64(x>>11) / float64(1<<53)
}

// createSearchJobs creates finished async-search jobs for tenant through the
// plugin's search store, each with the ids of up to `results` live entities
// of the first model.
func createSearchJobs(ctx context.Context, s *session, conn *pgx.Conn, tenant, model string, jobs, results int) ([]string, error) {
	store, err := s.factory.AsyncSearchStore(ctx)
	if err != nil {
		return nil, err
	}
	tctx := tenantCtx(ctx, tenant, "user-search", "client-search")
	var ids []string
	rows, err := conn.Query(ctx, `SELECT entity_id FROM entities WHERE tenant_id = $1 AND model_name = $2 AND NOT deleted
		ORDER BY entity_id COLLATE "C" LIMIT $3`, tenant, model, results)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var jobIDs []string
	for j := 0; j < jobs; j++ {
		now := time.Now() // realtime: job creation and finish instants, outside any measured statement
		id := uuid.NewString()
		if err := store.CreateJob(tctx, &spi.SearchJob{ID: id, TenantID: spi.TenantID(tenant), Status: "RUNNING",
			ModelRef: spi.ModelRef{EntityName: model, ModelVersion: "1"}, Condition: json.RawMessage(`{}`),
			PointInTime: now, SearchOpts: json.RawMessage(`{}`), CreateTime: now}); err != nil {
			return nil, err
		}
		n := len(ids) >> j
		if err := store.SaveResults(tctx, id, 1, func(yield func(string) bool) {
			for _, e := range ids[:n] {
				if !yield(e) {
					return
				}
			}
		}); err != nil {
			return nil, err
		}
		if err := store.UpdateJobStatus(tctx, id, 1, "SUCCESSFUL", n, "", now, 1); err != nil {
			return nil, err
		}
		jobIDs = append(jobIDs, id)
	}
	return jobIDs, nil
}
