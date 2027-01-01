//go:build perf

package perf

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/jackc/pgx/v5"
)

// datasetParams identify a dataset: a container whose dataset was generated
// with other parameters is not reused.
type datasetParams struct {
	Shape          string   `json:"shape"`
	Tier           string   `json:"tier"`
	Entities       int      `json:"entitiesPerModel"`
	Models         []string `json:"models"`
	VersionsMean   float64  `json:"versionsMean"`
	DeleteRate     float64  `json:"deleteRate"`
	RecreateRate   float64  `json:"recreateRate"`
	ZipfS          float64  `json:"zipfS"`
	Seed           int64    `json:"seed"`
	TimelineDays   int      `json:"timelineDays"`
	SmallTenants   int      `json:"smallTenants"`
	LargeShare     float64  `json:"largeShare"`
	SchedRate      float64  `json:"schedRate"`
	SharedBuffers  string   `json:"sharedBuffers"`
	EffectiveCache string   `json:"effectiveCacheSize"`
	EntityPeriods  bool     `json:"entityPeriods"` // the installation mode
	// The plugin and generator the dataset was made by: the plugin's latest
	// migration, which the schema was migrated to, and a digest of the bulk
	// generator's SQL.
	MigrationVersion uint   `json:"migrationVersion"`
	GeneratorSHA256  string `json:"generatorSha256"`
}

// migrationsDir is the plugin's migrations, relative to this package (go test
// runs in it): the files postgres.Migrate embeds.
const migrationsDir = "../migrations"

// latestMigration returns the highest migration version in migrationsDir.
func latestMigration() (uint, error) {
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.up.sql"))
	if err != nil {
		return 0, err
	}
	var latest uint
	for _, f := range files {
		n, _, _ := strings.Cut(filepath.Base(f), "_")
		v, err := strconv.ParseUint(n, 10, 32)
		if err != nil {
			return 0, fmt.Errorf("migration file %s: %w", f, err)
		}
		latest = max(latest, uint(v))
	}
	if latest == 0 {
		return 0, fmt.Errorf("no migrations in %s", migrationsDir)
	}
	return latest, nil
}

// generatorRevision stands for the Go side of the generator that is not
// derived from the SPI (scheduled tasks, search jobs, the shape of the claim
// rows): bump it when that side changes what it writes, so a kept dataset made
// by the old one is refused. The claim tokens themselves are covered by
// generatorDigest directly.
const generatorRevision = "2"

// claimSampleDoc is the fixed document whose claims, under the order model's
// unique keys, stand for the claim format in the digest. It must give a value
// to every field of every unique key the generator writes, in that field's
// declared type, so that each token format the generator writes is covered;
// add a field here when a key gains one or a field's type changes.
const claimSampleDoc = `{"ref":"ORD-0000000001"}`

// sampleClaims derives the claims spi.ComputeClaims gives claimSampleDoc under
// the unique keys of the order model: what loadClaims and the replay write as
// claim rows, so a change to the SPI's claim tokens shows here.
func sampleClaims() ([]spi.UniqueClaim, error) {
	return spi.ComputeClaims(uniqueKeys(modelSpec{Name: "order", Unique: true}), []byte(claimSampleDoc))
}

// generatorDigest is the SHA-256 of the bulk generator's SQL, of
// generatorRevision and of the sample claims.
func generatorDigest() string {
	claims, err := sampleClaims()
	if err != nil {
		// The sample is fixed; a failure is a harness defect, and a digest
		// that hashes the error cannot match a dataset's.
		return digestOf(nil) + "!" + err.Error()
	}
	return digestOf(claims)
}

// digestOf hashes the generator's SQL, its revision and claims.
func digestOf(claims []spi.UniqueClaim) string {
	h := sha256.New()
	for _, s := range []string{generatorRevision, harnessSchemaSQL, planInsertSQL, insertEntitiesSQL, insertVersionsSQL, insertPeriodsSQL,
		strings.Join(claimColumns, ",")} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	for _, c := range claims {
		for _, s := range []string{c.KeyID, c.Signature} {
			h.Write([]byte(s))
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func paramsOf(c Config) (datasetParams, error) {
	mig, err := latestMigration()
	if err != nil {
		return datasetParams{}, err
	}
	p := datasetParams{MigrationVersion: mig, GeneratorSHA256: generatorDigest(), Shape: c.DataShape(), Tier: c.Tier, Entities: c.Entities, VersionsMean: c.VersionsMean,
		DeleteRate: c.DeleteRate, RecreateRate: c.RecreateRate, ZipfS: c.ZipfS, Seed: c.Seed,
		TimelineDays: c.TimelineDays, SchedRate: c.SchedRate,
		SharedBuffers: c.SharedBuffers, EffectiveCache: c.EffectiveCache, EntityPeriods: c.EntityPeriods}
	if p.Shape != ScenarioSingle {
		p.SmallTenants = c.SmallTenants
	}
	if p.Shape == ScenarioOneLarge {
		p.LargeShare = c.LargeShare
	}
	for _, m := range c.Models {
		p.Models = append(p.Models, m.Name)
	}
	return p, nil
}

// checkReuse decides whether a kept dataset can be reused for want. A
// dataset migrated to an older migration than the plugin's latest is reused
// after migrating it (migrate is true; the caller migrates it and checks the
// generator against the migrated schema again). One made by another
// generator, migrated past the plugin's latest, or generated with other
// parameters is refused.
func checkReuse(container string, stored, want datasetParams) (migrate bool, err error) {
	const drop = "; drop it (CYODA_PERF_ACTION=drop) and generate it again, or name another CYODA_PERF_CONTAINER"
	if stored.GeneratorSHA256 != want.GeneratorSHA256 {
		return false, fmt.Errorf("container %s holds a dataset made by another version of the bulk generator%s", container, drop)
	}
	if stored.MigrationVersion > want.MigrationVersion {
		return false, fmt.Errorf("container %s holds a dataset migrated to migration %d, past the plugin's latest (%d)%s",
			container, stored.MigrationVersion, want.MigrationVersion, drop)
	}
	same := stored
	same.MigrationVersion = want.MigrationVersion
	if !reflect.DeepEqual(same, want) {
		got, _ := json.Marshal(stored)
		return false, fmt.Errorf("container %s holds a dataset generated with other parameters (%s)%s", container, got, drop)
	}
	return stored.MigrationVersion < want.MigrationVersion, nil
}

// dropAtEnd reports whether the run removes the dataset when it ends: a plain
// run that created it. A reused dataset was kept on purpose.
func dropAtEnd(c Config, created bool) bool {
	return c.Action == "run" && !c.Keep && created
}

// datasetInfo is what the generator recorded about a dataset.
type datasetInfo struct {
	Params        datasetParams    `json:"params"`
	T0us          int64            `json:"t0us"`
	T1us          int64            `json:"t1us"`
	GeneratedAt   time.Time        `json:"generatedAt"`
	GenerateSecs  float64          `json:"generateSeconds"`
	EstimateBytes int64            `json:"estimateBytes"`
	ArmedAtMs     int64            `json:"armedAtMs"` // the instant the scheduled tasks were armed at
	Shape         shapeResult      `json:"shapeCheck"`
	Stats         map[string]int64 `json:"stats"`
	Tables        []tableSize      `json:"tables"`
	DatabaseBytes int64            `json:"databaseBytes"`
	Reused        bool             `json:"reused"`
	// GeneratedAtMigration is the migration the dataset was generated at,
	// when it was migrated since (Params carries the current one).
	GeneratedAtMigration uint `json:"generatedAtMigration,omitempty"`
}

type tableSize struct {
	Table      string `json:"table"`
	Rows       int64  `json:"rows"`
	HeapBytes  int64  `json:"heapBytes"`
	ToastBytes int64  `json:"toastBytes"`
	IndexBytes int64  `json:"indexBytes"`
	TotalBytes int64  `json:"totalBytes"`
}

// checkBudget refuses a dataset that would not fit: its estimated size plus
// WAL headroom must fit the budget and the VM's free space less the reserve
// other work needs. A refusal removes the container and volume this run
// created for the dataset (a reused one is left alone), so a refused run
// leaves nothing behind.
func checkBudget(ctx context.Context, pc *pgContainer, c Config, entities int) (int64, error) {
	est, err := checkBudgetFits(ctx, pc, c, entities)
	if err != nil && pc.Created {
		if derr := pc.drop(context.Background()); derr != nil {
			return est, fmt.Errorf("%w (removing container %s and volume %s also failed: %v)", err, pc.Name, pc.Volume, derr)
		}
	}
	return est, err
}

func checkBudgetFits(ctx context.Context, pc *pgContainer, c Config, entities int) (int64, error) {
	est := estimateDatasetBytes(c, entities)
	need := est + walHeadroomBytes
	if need > c.DiskBudgetBytes {
		return est, fmt.Errorf("dataset needs about %s (estimate %s + WAL %s), over the budget of %s; choose a smaller tier or CYODA_PERF_ENTITIES",
			gib(need), gib(est), gib(walHeadroomBytes), gib(c.DiskBudgetBytes))
	}
	free, err := pc.freeBytes(ctx)
	if err != nil {
		return est, err
	}
	if need > free-c.DiskReserve {
		return est, fmt.Errorf("dataset needs about %s but the Docker VM has %s free and %s is reserved for other work",
			gib(need), gib(free), gib(c.DiskReserve))
	}
	return est, nil
}

func gib(b int64) string { return fmt.Sprintf("%.2f GiB", float64(b)/(1<<30)) }

// readDataset returns the recorded dataset, or nil when there is none.
func readDataset(ctx context.Context, conn *pgx.Conn) (*datasetInfo, bool, error) {
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('perf_harness.dataset') IS NOT NULL`).Scan(&exists); err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, nil
	}
	var info []byte
	var complete bool
	err := conn.QueryRow(ctx, `SELECT coalesce(info, jsonb_build_object('params', params)), complete FROM perf_harness.dataset WHERE id = 1`).Scan(&info, &complete)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var d datasetInfo
	if err := json.Unmarshal(info, &d); err != nil {
		return nil, false, err
	}
	return &d, complete, nil
}

// prepareDataset reuses the container's dataset when it was generated with
// the same parameters, or generates it: budget check, shape check, then the
// bulk load.
func prepareDataset(ctx context.Context, pc *pgContainer, c Config, log logf) (*datasetInfo, error) {
	dsn, err := pc.dsn(ctx, ownerRole, dbName)
	if err != nil {
		return nil, err
	}
	conn, err := connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	want, err := paramsOf(c)
	if err != nil {
		return nil, err
	}
	if d, complete, err := readDataset(ctx, conn); err != nil {
		return nil, err
	} else if d != nil {
		migrate, err := checkReuse(pc.Name, d.Params, want)
		if err != nil {
			return nil, err
		}
		if !complete {
			return nil, fmt.Errorf("container %s holds an incomplete dataset (an earlier generation stopped); drop it with CYODA_PERF_ACTION=drop", pc.Name)
		}
		if migrate {
			if err := migrateDataset(ctx, pc, c, conn, dsn, d, want, log); err != nil {
				return nil, err
			}
		}
		log("reusing the dataset in %s (generated %s, migration %d)", pc.Name, d.GeneratedAt.Format(time.RFC3339), d.Params.MigrationVersion)
		d.Reused = true
		return d, nil
	}

	est, err := checkBudget(ctx, pc, c, c.Entities)
	if err != nil {
		return nil, err
	}
	log("dataset %s/%s: %d entities per model x %d models, estimated %s", want.Shape, want.Tier, c.Entities, len(c.Models), gib(est))

	// The gate: the bulk generator runs only if its rows match rows the
	// plugin's API wrote.
	shape, err := shapeCheck(ctx, pc, c, log)
	if err != nil {
		return nil, err
	}

	start := time.Now() // realtime: generation duration
	if err := migrateDatabase(ctx, dsn, c.EntityPeriods); err != nil {
		return nil, err
	}
	sess, err := openSession(ctx, dsn, 16)
	if err != nil {
		return nil, err
	}
	defer sess.close()
	if err := installHarness(ctx, conn); err != nil {
		return nil, err
	}
	pj, _ := json.Marshal(want)
	if _, err := conn.Exec(ctx, `INSERT INTO perf_harness.dataset (id, params) VALUES (1, $1)`, pj); err != nil {
		return nil, err
	}

	p := paramsFrom(c, time.Now().Add(-time.Hour)) // realtime: the history ends an hour before generation, so no submit_times rows are due
	tenants := c.Tenants()
	var ids []string
	for _, t := range tenants {
		if err := saveModels(ctx, sess, t.ID, c.Models); err != nil {
			return nil, err
		}
		if err := planTenant(ctx, conn, t.ID, structSeed(c.Seed, t.ID), c.Models, t.Entities, p); err != nil {
			return nil, err
		}
		ids = append(ids, t.ID)
	}
	log("plan materialised for %d tenant(s); loading", len(tenants))
	if err := loadFromPlan(ctx, conn, ids, log); err != nil {
		return nil, err
	}
	if err := requireHistory(ctx, conn, ids, log); err != nil {
		return nil, err
	}
	for _, t := range ids {
		if err := loadClaims(ctx, conn, t, c.Models); err != nil {
			return nil, err
		}
	}
	// The stamp floor above every generated stamp, as migration 000016 seeds
	// it from stored stamps.
	if _, err := conn.Exec(ctx, `SELECT setval('cyoda_stamp_floor', greatest(
		(SELECT last_value FROM cyoda_stamp_floor), (SELECT max(stamp_us) FROM perf_harness.plan_rows)), true)`); err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `TRUNCATE perf_harness.plan_rows`); err != nil {
		return nil, err
	}
	armed := 0
	armedAt := time.Now().UnixMilli() // realtime: the scheduled tasks' due times are spread around the generation instant
	for _, t := range ids {
		n, err := armScheduledTasks(ctx, sess, conn, t, c.SchedRate, c.Seed, armedAt)
		if err != nil {
			return nil, err
		}
		armed += n
	}
	for _, mt := range c.MeasuredTenants() {
		if mt.ID == newTenantID {
			continue
		}
		if _, err := createSearchJobs(ctx, sess, conn, mt.ID, c.Models[0].Name, c.SearchJobs, 10000); err != nil {
			return nil, err
		}
	}
	log("claims, %d scheduled tasks and search jobs written; VACUUM (ANALYZE)", armed)
	// A long-running database has been vacuumed and analysed by autovacuum;
	// this brings the fresh load to that state.
	if _, err := conn.Exec(ctx, `VACUUM (ANALYZE)`); err != nil {
		return nil, err
	}
	// The load's dirty pages are written now, not by a checkpoint during
	// the measurement.
	if err := pc.checkpoint(ctx); err != nil {
		return nil, err
	}
	info := &datasetInfo{Params: want, T0us: p.T0us, T1us: p.T1us, ArmedAtMs: armedAt,
		GeneratedAt:   time.Now().UTC(),            // realtime: generation record
		GenerateSecs:  time.Since(start).Seconds(), // realtime: generation duration
		EstimateBytes: est, Shape: shape}
	if err := describeDataset(ctx, conn, info); err != nil {
		return nil, err
	}
	ij, _ := json.Marshal(info)
	if _, err := conn.Exec(ctx, `UPDATE perf_harness.dataset SET complete = true, info = $1 WHERE id = 1`, ij); err != nil {
		return nil, err
	}
	log("dataset generated in %.0fs: %s on disk (estimate %s)", info.GenerateSecs, gib(info.DatabaseBytes), gib(est))
	return info, nil
}

// shapeCheck runs the generator's gate in a scratch database migrated to the
// plugin's latest migration: the bulk rows must match rows the plugin's API
// wrote.
func shapeCheck(ctx context.Context, pc *pgContainer, c Config, log logf) (shapeResult, error) {
	sdb, err := prepareShapeDB(ctx, pc, c, 200, log)
	if err != nil {
		return shapeResult{}, fmt.Errorf("shape check: %w", err)
	}
	shape, err := compareShape(ctx, sdb.conn, apiSampleTenant, genSampleTenant)
	sdb.close()
	if err != nil {
		return shapeResult{}, fmt.Errorf("shape check: %w", err)
	}
	if len(shape.Mismatches) > 0 {
		return shapeResult{}, fmt.Errorf("shape check failed, the bulk generator is not allowed:\n%s", strings.Join(shape.Mismatches, "\n"))
	}
	log("shape check passed: %d version rows and %d current rows match the API-written sample on %d keys",
		shape.VersionPairs, shape.EntityPairs, shape.ProfileKeys)
	return shape, nil
}

// migrateDataset brings a kept dataset to the plugin's latest migration.
// First the shape check, in a scratch database at the latest migration: the
// generator's rows must still match what the plugin writes, and a failure
// refuses the dataset before it is changed. Then the plugin's migrations on
// the kept database, the column check against its migrated tables, the
// harness schema again, statistics for what the migrations added, a
// checkpoint, and the new migration recorded.
func migrateDataset(ctx context.Context, pc *pgContainer, c Config, conn *pgx.Conn, dsn string, d *datasetInfo,
	want datasetParams, log logf) error {
	const regenerate = "drop it (CYODA_PERF_ACTION=drop) and generate it again"
	log("dataset in %s was migrated to migration %d; migrating it to %d", pc.Name, d.Params.MigrationVersion, want.MigrationVersion)
	shape, err := shapeCheck(ctx, pc, c, log)
	if err != nil {
		return fmt.Errorf("%w\nthe generator no longer matches what the plugin writes; the kept dataset in %s is left as it was: %s",
			err, pc.Name, regenerate)
	}
	if err := migrateDatabase(ctx, dsn, c.EntityPeriods); err != nil {
		return fmt.Errorf("migrate the kept dataset: %w", err)
	}
	unwritten, err := checkColumns(ctx, conn)
	if err != nil {
		return err
	}
	if len(unwritten) > 0 {
		return fmt.Errorf("the migrated dataset in %s has columns the bulk rows do not write:\n%s\n%s",
			pc.Name, strings.Join(unwritten, "\n"), regenerate)
	}
	if err := installHarness(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `ANALYZE`); err != nil {
		return err
	}
	if err := pc.checkpoint(ctx); err != nil {
		return err
	}
	if d.GeneratedAtMigration == 0 {
		d.GeneratedAtMigration = d.Params.MigrationVersion
	}
	d.Params, d.Shape = want, shape
	pj, _ := json.Marshal(want)
	ij, _ := json.Marshal(d)
	if _, err := conn.Exec(ctx, `UPDATE perf_harness.dataset SET params = $1, info = $2 WHERE id = 1`, pj, ij); err != nil {
		return err
	}
	return nil
}

// describeDataset measures the dataset: table sizes, row counts and the
// profile's distribution figures.
func describeDataset(ctx context.Context, conn *pgx.Conn, info *datasetInfo) error {
	info.Tables = nil
	tables := []string{"entities", "entity_versions", "unique_claims", "scheduled_tasks", "search_jobs", "search_job_results", "models"}
	if info.Params.EntityPeriods {
		tables = append(tables, "entity_periods")
	}
	for _, t := range tables {
		var ts tableSize
		ts.Table = t
		if err := conn.QueryRow(ctx, `SELECT c.reltuples::bigint, pg_relation_size(c.oid),
				coalesce(pg_total_relation_size(nullif(c.reltoastrelid, 0)), 0),
				pg_indexes_size(c.oid), pg_total_relation_size(c.oid)
			FROM pg_class c WHERE c.oid = $1::regclass`, t).Scan(&ts.Rows, &ts.HeapBytes, &ts.ToastBytes, &ts.IndexBytes, &ts.TotalBytes); err != nil {
			return fmt.Errorf("size of %s: %w", t, err)
		}
		info.Tables = append(info.Tables, ts)
	}
	if err := conn.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&info.DatabaseBytes); err != nil {
		return err
	}
	info.Stats = map[string]int64{}
	var entities, live, versions, deletes, recreates, docBytes, storedBytes int64
	if err := conn.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE NOT deleted) FROM entities`).Scan(&entities, &live); err != nil {
		return err
	}
	if err := conn.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE change_type = 'DELETED') FROM entity_versions`).Scan(&versions, &deletes); err != nil {
		return err
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM entities e WHERE NOT e.deleted AND EXISTS (
		SELECT 1 FROM entity_versions v WHERE v.tenant_id = e.tenant_id AND v.entity_id = e.entity_id
		  AND v.change_type = 'DELETED')`).Scan(&recreates); err != nil {
		return err
	}
	if err := conn.QueryRow(ctx, `SELECT coalesce(avg(octet_length(doc::text)), 0)::bigint, coalesce(avg(pg_column_size(doc)), 0)::bigint
		FROM entity_versions TABLESAMPLE SYSTEM (5)`).Scan(&docBytes, &storedBytes); err != nil {
		return err
	}
	info.Stats["entities"] = entities
	info.Stats["liveEntities"] = live
	info.Stats["versions"] = versions
	info.Stats["versionsPer1000Entities"] = versions * 1000 / max(entities, 1)
	info.Stats["deletedVersions"] = deletes
	info.Stats["recreatedEntities"] = recreates
	info.Stats["avgDocTextBytes"] = docBytes
	info.Stats["avgDocStoredBytes"] = storedBytes
	return nil
}
