//go:build perf

package perf

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The harness is configured from CYODA_PERF_* environment variables only, so a
// run is reproducible from its command line. README.md lists them.

// Scenario names. Each data scenario (single, many-small, one-large) is its own
// dataset; new-tenant runs on the single dataset and loads its tenant at run
// time.
const (
	ScenarioSingle    = "single"
	ScenarioManySmall = "many-small"
	ScenarioOneLarge  = "one-large"
	ScenarioNewTenant = "new-tenant"
)

// tierEntities is the per-model entity count of each growth tier, summed over
// all tenants of the dataset. The three tiers span 10x; their sizes are what
// fits the disk budget with the profile's documents and version depth (see
// estimateDatasetBytes and README.md).
var tierEntities = map[string]int{
	"S": 7_500,
	"M": 25_000,
	"L": 75_000,
}

// modelSpec is one entity model of the profile.
type modelSpec struct {
	Name   string // model_name
	Prefix string // prefix of the unique "ref" field
	States int    // number of workflow states (5..20)
	// Unique is true for the model that declares a unique key on $.ref, so
	// unique_claims carries one row per live entity of that model.
	Unique bool
}

// allModels are the models a dataset draws from, in order; CYODA_PERF_MODELS
// takes the first n.
var allModels = []modelSpec{
	{Name: "order", Prefix: "ORD", States: 12, Unique: true},
	{Name: "customer", Prefix: "CUS", States: 6},
	{Name: "shipment", Prefix: "SHP", States: 18},
	{Name: "invoice", Prefix: "INV", States: 9},
	{Name: "ticket", Prefix: "TKT", States: 15},
}

// Config is one harness run.
type Config struct {
	Action   string // run | generate | drop
	Scenario string
	Tier     string
	// Entities is the per-model entity count over all tenants (from the tier
	// unless CYODA_PERF_ENTITIES overrides it).
	Entities int
	Models   []modelSpec
	// EntityPeriods is the installation mode of the dataset's schema: with the
	// period table, or without it.
	EntityPeriods bool

	VersionsMean float64 // mean versions per entity
	DeleteRate   float64 // share of entities with a delete
	RecreateRate float64 // share of deleted entities saved again after the delete
	ZipfS        float64 // state skew exponent
	Seed         int64
	TimelineDays int // the history spans this many days, ending one hour ago

	SmallTenants   int     // many-small: tenants; one-large: small tenants besides the large one
	LargeShare     float64 // one-large: the large tenant's share of each model
	NewTenantShare float64 // new-tenant: the new tenant's entities as a share of Entities
	SchedRate      float64 // share of live entities with a WAITING scheduled task
	SearchJobs     int     // search jobs per measured tenant

	Container       string
	Image           string
	SharedBuffers   string
	EffectiveCache  string
	Memory          string // docker --memory: bounds the container's page cache
	DiskBudgetBytes int64
	DiskReserve     int64
	Keep            bool

	Overlays   []string
	Reps       int
	Cold       bool
	DropCaches bool
	OutDir     string
}

func envStr(k, d string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return d
}

func envInt(k string, d int) (int, error) {
	v := envStr(k, "")
	if v == "" {
		return d, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return n, nil
}

func envFloat(k string, d float64) (float64, error) {
	v := envStr(k, "")
	if v == "" {
		return d, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return f, nil
}

func envBool(k string, d bool) (bool, error) {
	v := envStr(k, "")
	if v == "" {
		return d, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", k, err)
	}
	return b, nil
}

// LoadConfig reads the run's configuration from the environment.
func LoadConfig() (Config, error) {
	var c Config
	var err error
	errs := []error{}
	geti := func(k string, d int) int {
		n, e := envInt(k, d)
		if e != nil {
			errs = append(errs, e)
		}
		return n
	}
	getf := func(k string, d float64) float64 {
		f, e := envFloat(k, d)
		if e != nil {
			errs = append(errs, e)
		}
		return f
	}
	getb := func(k string, d bool) bool {
		b, e := envBool(k, d)
		if e != nil {
			errs = append(errs, e)
		}
		return b
	}

	c.Action = envStr("CYODA_PERF_ACTION", "run")
	c.Scenario = envStr("CYODA_PERF_SCENARIO", ScenarioSingle)
	c.Tier = strings.ToUpper(envStr("CYODA_PERF_TIER", "S"))
	n, ok := tierEntities[c.Tier]
	if !ok {
		errs = append(errs, fmt.Errorf("CYODA_PERF_TIER: unknown tier %q (S, M, L)", c.Tier))
	}
	c.Entities = geti("CYODA_PERF_ENTITIES", n)
	models := geti("CYODA_PERF_MODELS", 3)
	if models < 1 || models > len(allModels) {
		errs = append(errs, fmt.Errorf("CYODA_PERF_MODELS: %d outside 1..%d", models, len(allModels)))
	} else {
		c.Models = allModels[:models]
	}
	c.EntityPeriods = getb("CYODA_PERF_ENTITY_PERIODS", true)
	c.VersionsMean = getf("CYODA_PERF_VERSIONS_MEAN", 6)
	c.DeleteRate = getf("CYODA_PERF_DELETE_RATE", 0.02)
	c.RecreateRate = getf("CYODA_PERF_RECREATE_RATE", 0.5)
	c.ZipfS = getf("CYODA_PERF_ZIPF_S", 1.2)
	c.Seed = int64(geti("CYODA_PERF_SEED", 1))
	c.TimelineDays = geti("CYODA_PERF_TIMELINE_DAYS", 365)
	c.SmallTenants = geti("CYODA_PERF_SMALL_TENANTS", 0)
	c.LargeShare = getf("CYODA_PERF_LARGE_SHARE", 0.5)
	c.NewTenantShare = getf("CYODA_PERF_NEW_TENANT_SHARE", 0.1)
	c.SchedRate = getf("CYODA_PERF_SCHED_RATE", 0.02)
	c.SearchJobs = geti("CYODA_PERF_SEARCH_JOBS", 3)

	c.Image = envStr("CYODA_PERF_IMAGE", "postgres:18-alpine")
	c.SharedBuffers = envStr("CYODA_PERF_SHARED_BUFFERS", "256MB")
	c.EffectiveCache = envStr("CYODA_PERF_EFFECTIVE_CACHE_SIZE", "1GB")
	c.Memory = envStr("CYODA_PERF_MEMORY", "2g")
	c.DiskBudgetBytes = int64(getf("CYODA_PERF_DISK_BUDGET_GB", 12) * (1 << 30))
	c.DiskReserve = int64(getf("CYODA_PERF_DISK_RESERVE_GB", 4) * (1 << 30))
	c.Keep = getb("CYODA_PERF_KEEP", false)
	if v := envStr("CYODA_PERF_OVERLAYS", ""); v != "" {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.Overlays = append(c.Overlays, p)
			}
		}
	}
	c.Reps = geti("CYODA_PERF_REPS", 5)
	c.Cold = getb("CYODA_PERF_COLD", true)
	c.DropCaches = getb("CYODA_PERF_DROP_CACHES", false)
	// Results default to the user's own cache directory, not a shared
	// temporary one where another user could plant the predictable run path.
	if c.OutDir = envStr("CYODA_PERF_OUT", ""); c.OutDir == "" {
		cache, cerr := os.UserCacheDir()
		if cerr != nil {
			errs = append(errs, fmt.Errorf("CYODA_PERF_OUT unset and no user cache directory: %w", cerr))
		}
		c.OutDir = filepath.Join(cache, "cyoda-perf")
	}

	switch c.Scenario {
	case ScenarioSingle, ScenarioNewTenant:
	case ScenarioManySmall:
		if c.SmallTenants == 0 {
			c.SmallTenants = 200
		}
	case ScenarioOneLarge:
		if c.SmallTenants == 0 {
			c.SmallTenants = 100
		}
	default:
		errs = append(errs, fmt.Errorf("CYODA_PERF_SCENARIO: unknown scenario %q", c.Scenario))
	}
	switch c.Action {
	case "run", "generate", "drop":
	default:
		errs = append(errs, fmt.Errorf("CYODA_PERF_ACTION: unknown action %q (run, generate, drop)", c.Action))
	}
	if c.VersionsMean < 1 {
		errs = append(errs, fmt.Errorf("CYODA_PERF_VERSIONS_MEAN must be >= 1"))
	}
	if c.Scenario == ScenarioNewTenant && len(c.Overlays) > 0 {
		errs = append(errs, fmt.Errorf("CYODA_PERF_OVERLAYS: not with the new-tenant scenario: each layout is analysed, "+
			"which samples the new tenant the scenario keeps unsampled"))
	}
	if c.Reps < 1 {
		errs = append(errs, fmt.Errorf("CYODA_PERF_REPS must be >= 1"))
	}
	c.Container = envStr("CYODA_PERF_CONTAINER", "cyoda-perf-"+c.DataShape()+"-"+strings.ToLower(c.Tier))
	if len(errs) > 0 {
		err = fmt.Errorf("perf config: %v", errs)
	}
	return c, err
}

// DataShape is the dataset the scenario measures: new-tenant runs on the
// single-tenant dataset.
func (c Config) DataShape() string {
	if c.Scenario == ScenarioNewTenant {
		return ScenarioSingle
	}
	return c.Scenario
}

// tenantPlan is one tenant of a dataset and its entity count per model.
type tenantPlan struct {
	ID       string
	Entities int
}

// Tenants returns the dataset's tenants. The counts sum to Entities per model.
func (c Config) Tenants() []tenantPlan {
	switch c.DataShape() {
	case ScenarioManySmall:
		return splitTenants("t-small-", c.SmallTenants, c.Entities)
	case ScenarioOneLarge:
		large := int(math.Round(float64(c.Entities) * c.LargeShare))
		return append([]tenantPlan{{ID: "t-large", Entities: large}},
			splitTenants("t-small-", c.SmallTenants, c.Entities-large)...)
	default:
		return []tenantPlan{{ID: "t-main", Entities: c.Entities}}
	}
}

func splitTenants(prefix string, n, total int) []tenantPlan {
	out := make([]tenantPlan, n)
	for i := range out {
		e := total / n
		if i < total%n {
			e++
		}
		out[i] = tenantPlan{ID: fmt.Sprintf("%s%04d", prefix, i+1), Entities: e}
	}
	return out
}

// MeasuredTenants are the tenants the catalog runs against, with the role the
// report names them by.
func (c Config) MeasuredTenants() []measuredTenant {
	switch c.Scenario {
	case ScenarioManySmall:
		return []measuredTenant{{Role: "small", ID: "t-small-0001"}}
	case ScenarioOneLarge:
		return []measuredTenant{{Role: "large", ID: "t-large"}, {Role: "small", ID: "t-small-0001"}}
	case ScenarioNewTenant:
		return []measuredTenant{{Role: "new-unsampled", ID: newTenantID}}
	default:
		return []measuredTenant{{Role: "single", ID: "t-main"}}
	}
}

type measuredTenant struct {
	Role string
	ID   string
}

// newTenantID is the tenant the new-tenant scenario loads at run time.
const newTenantID = "t-new"

// stateNames returns a model's workflow states in rank order (the first is the
// most frequent).
func stateNames(m modelSpec) []string {
	out := make([]string, m.States)
	for i := range out {
		out[i] = fmt.Sprintf("%s_s%02d", m.Name, i)
	}
	return out
}

// zipfThresholds returns the lower bucket bounds width_bucket takes to draw a
// state index from a uniform u: [0, c1, ..., c(k-1)], where ci is the
// cumulative Zipf weight of the first i states.
func zipfThresholds(k int, s float64) []float64 {
	w := make([]float64, k)
	var sum float64
	for i := range w {
		w[i] = 1 / math.Pow(float64(i+1), s)
		sum += w[i]
	}
	out := make([]float64, k)
	var cum float64
	for i := 1; i < k; i++ {
		cum += w[i-1] / sum
		out[i] = cum
	}
	return out
}
