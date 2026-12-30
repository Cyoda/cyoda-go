package app

import (
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/auth"
	"github.com/cyoda/cyoda-go/internal/cluster"
	"github.com/cyoda/cyoda-go/internal/contract"
	"github.com/cyoda/cyoda-go/internal/scheduler"
)

type Config struct {
	HTTPPort          int
	HTTP              HTTPConfig
	ContextPath       string
	ErrorResponseMode string
	MaxStateVisits    int
	LogLevel          string
	// Version is the ldflag-injected binary version string reported in the
	// REST /help payload. Defaults to "dev" when unset.
	Version        string
	IAM            IAMConfig
	GRPC           GRPCConfig
	Admin          AdminConfig
	CORS           CORSConfig
	StorageBackend string
	// ClockControlEnabled builds the controllable test clock, gives it to the
	// storage plugin and every business-time reader, and accepts POST
	// /platform/clock. A test feature: CYODA_CLOCK_CONTROL_ENABLED, default
	// false.
	ClockControlEnabled bool
	StartupTimeout      time.Duration
	Cluster             cluster.Config
	SearchSnapshotTTL   time.Duration
	SearchReapInterval  time.Duration
	// ModelCacheLease is the baseline TTL for cached LOCKED model
	// descriptors: the bound on a stale entry when a model.invalidate
	// broadcast is lost. Actual expiry is jittered ±10% to prevent cross-
	// node herding. Defaults to 5m; tune via CYODA_MODEL_CACHE_LEASE.
	ModelCacheLease time.Duration
	OTelEnabled     bool
	// ExternalProcessing overrides the default gRPC processor dispatcher.
	// Used in tests to inject a LocalProcessingService.
	ExternalProcessing contract.ExternalProcessingService
	// StatsGroupMax is the cardinality ceiling for grouped-stats results
	// (POST /api/entity/stats/{entityName}/{modelVersion}/query). When the
	// service produces more distinct groupKey combinations than this value,
	// the request fails with 422 GROUP_CARDINALITY_EXCEEDED. Defaults to
	// 10000; tune via CYODA_STATS_GROUP_MAX. See spec D2.
	StatsGroupMax int
	// SearchMaxSortKeys caps the number of sort keys per search request.
	// Defaults to 16; tune via CYODA_SEARCH_MAX_SORT_KEYS.
	SearchMaxSortKeys int
	// SearchAsync bounds the async-search worker pool
	// (internal/domain/search.WorkerPool): how many workers drain the
	// submit queue and how deep that queue is before Submit starts
	// rejecting new jobs with a retryable 503. See SearchAsyncConfig.
	SearchAsync SearchAsyncConfig
	// SearchJobHeartbeatInterval is how often a running async-search
	// executor stamps its job's liveness (spi.AsyncSearchStore.Heartbeat)
	// and polls for a cross-node cancel/terminal status — starting the
	// moment the job is submitted (it heartbeats while queued, not only
	// while scanning), independent of scan progress.
	// CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL, default 15s. Must be > 0
	// (time.NewTicker panics on a non-positive duration); validated at
	// startup by ValidateSearchJobHeartbeat.
	SearchJobHeartbeatInterval time.Duration
	// SearchJobStaleAfter is how long a RUNNING async-search job may go
	// without a heartbeat (spi.AsyncSearchStore.ClaimStale's staleness
	// baseline — HeartbeatTime, stamped at CreateJob)
	// before the reaper (internal/domain/search.ReclaimStaleJobs, wired into
	// the reclaim ticker in app.go) claims it and re-executes it on a live
	// node (or fails it past the attempt cap). Must dominate
	// SearchJobHeartbeatInterval by a wide
	// margin so a merely slow heartbeat tick is never mistaken for a dead
	// executor — see ValidateSearchJobStaleAfter.
	// CYODA_SEARCH_JOB_STALE_AFTER, default 5m.
	SearchJobStaleAfter time.Duration
	// SearchJobMaxAttempts bounds how many executions an async-search job may
	// consume before it is failed: the initial run plus one per executor lost
	// without a graceful release (SearchJob.StaleClaims). A graceful handoff
	// (Release then reclaim) does not count. CYODA_SEARCH_JOB_MAX_ATTEMPTS,
	// default 3, minimum 1; 1 disables re-execution (a job is failed on its first executor loss).
	SearchJobMaxAttempts int
	// Scheduler configures how this node claims and runs due scheduled
	// tasks. See SchedulerConfig.
	Scheduler SchedulerConfig
	// Callout frames one compute-node callout: how many tries it gets and how
	// long a pnode waits for one cnode's answer. See CalloutConfig.
	Callout CalloutConfig
}

// HTTPConfig holds the receive-side timeouts applied to both the API server
// and the admin server. ReadHeaderTimeout, ReadTimeout and IdleTimeout bound
// how a request is received and how long an idle keep-alive connection is
// kept; none of them limits how long a handler runs (Go clears the read
// deadline once the body is drained). WriteTimeout does limit handler
// execution and ships disabled: the server imposes no time budget on work.
// Zero disables ReadTimeout and WriteTimeout outright. For ReadHeaderTimeout
// and IdleTimeout, zero instead means "use ReadTimeout" — Go's own
// net/http.Server fallback — so those two are off only when ReadTimeout is
// also zero.
type HTTPConfig struct {
	// BindAddress (CYODA_HTTP_BIND_ADDRESS) is the host the API listener
	// binds: a bare host, an IPv6 literal without brackets. Loopback by
	// default, as for the admin listener; a container sets 0.0.0.0.
	BindAddress       string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	// ServeGRPC (CYODA_HTTP_SERVE_GRPC, default false) makes the API listener
	// serve gRPC as well as HTTP. ReadTimeout and WriteTimeout do not apply to
	// gRPC requests. The health Check, which needs no token, keeps WriteTimeout
	// and has a short read limit of its own.
	ServeGRPC bool
}

// SearchAsyncConfig bounds the async-search worker pool
// (internal/domain/search.WorkerPool). Validated by ValidateSearchAsync at
// startup — config is a QA'd artefact, so an invalid value is a hard error,
// not silently clamped to the default.
type SearchAsyncConfig struct {
	// Workers is the number of goroutines draining the async-search submit
	// queue. CYODA_SEARCH_ASYNC_WORKERS, default 8.
	//
	// Documented default, not computed: a streaming search job holds its
	// scan connection for the run's duration plus, per chunk, a save
	// connection — so the worker count must stay within the postgres
	// connection budget. 8 workers <= (default 25 max conns - reserve) / 2
	// connections held at a job's peak.
	Workers int
	// QueueLen is the submit queue's capacity beyond the workers already
	// running. Once both are exhausted, Submit returns ErrQueueFull,
	// surfaced as a retryable 503 SEARCH_QUEUE_FULL.
	// CYODA_SEARCH_ASYNC_QUEUE, default 256.
	QueueLen int
	// MaxPerTenant caps how many async-search jobs one tenant may have in
	// flight on this node — queued and executing together. Over-cap
	// submissions get the same retryable 503 SEARCH_QUEUE_FULL as pool
	// backpressure. CYODA_SEARCH_ASYNC_MAX_PER_TENANT, default: Workers.
	//
	// The pool is shared by every tenant, so without this one tenant's
	// burst takes every worker AND fills the queue, and every other tenant
	// is answered 503 until those jobs finish — for an async search, up to
	// the backend's whole async-scan ceiling.
	//
	// Defaulting to Workers (rather than a fraction of it) is deliberate: a
	// tenant may still saturate the RUNNING set, so a single-tenant
	// deployment never idles workers it paid for, but it can never hold
	// more than Workers queue slots, so the remaining QueueLen always
	// belongs to other tenants and their submissions are accepted and
	// served as workers free up.
	//
	// 0 disables the cap entirely, restoring first-come-first-served across
	// tenants. Negative is a hard startup error (ValidateSearchAsync).
	MaxPerTenant int
}

// SchedulerConfig controls the scheduler: how often a node claims due
// scheduled tasks, how many runs it holds, how it proves itself alive, how it
// retries and how it drains. Same fields, names and order as
// scheduler.Config, which it converts to.
type SchedulerConfig struct {
	// Enabled: CYODA_SCHEDULER_ENABLED, default true.
	Enabled bool
	// ScanInterval: CYODA_SCHEDULER_SCAN_INTERVAL, default 1s, > 0.
	ScanInterval time.Duration
	// MaxRuns: CYODA_SCHEDULER_MAX_RUNS, default 8, >= 1.
	MaxRuns int
	// MaxRunsPerTenant: CYODA_SCHEDULER_MAX_RUNS_PER_TENANT, default 4, 1..MaxRuns.
	MaxRunsPerTenant int
	// HeartbeatInterval: CYODA_SCHEDULER_HEARTBEAT_INTERVAL, default 15s, > 0.
	HeartbeatInterval time.Duration
	// StaleAfter: CYODA_SCHEDULER_STALE_AFTER, default 2m,
	// >= scheduler.MinStaleAfter(HeartbeatInterval). The same on every node.
	StaleAfter time.Duration
	// MaxLostOwners: CYODA_SCHEDULER_MAX_LOST_OWNERS, default 3, >= 1.
	MaxLostOwners int
	// RetryDelay: CYODA_SCHEDULER_RETRY_DELAY, default 30s, > 0.
	RetryDelay time.Duration
	// RetryDelayMax: CYODA_SCHEDULER_RETRY_DELAY_MAX, default 15m, >= RetryDelay.
	RetryDelayMax time.Duration
	// ShutdownDrain: CYODA_SCHEDULER_SHUTDOWN_DRAIN, default 20s, >= 0.
	ShutdownDrain time.Duration
}

// CalloutConfig holds the server-side settings of a compute-node callout
// (a processor, criterion or function request).
type CalloutConfig struct {
	// EndpointsFile (CYODA_CALLOUT_ENDPOINTS_FILE) names the operator's list
	// of compute-node endpoints. Empty, the default, means no endpoints.
	EndpointsFile string
	// ReadyTimeout is how long one callout waits, over all its tries of
	// endpoints, for an endpoint to say it is ready.
	// CYODA_CALLOUT_READY_TIMEOUT_MS, default 20000, must be >= 1.
	ReadyTimeout time.Duration
	// FixedNumRetries is the number of retries after the first try for a
	// callout whose retryPolicy is FIXED or unset; NONE always means one try.
	// CYODA_RETRY_FIXED_NUM_RETRIES, default 3, must be >= 0.
	FixedNumRetries int
	// ResponseTimeout is the answer limit used when the workflow author set no
	// positive responseTimeoutMs on the callout.
	// CYODA_CALLOUT_RESPONSE_TIMEOUT_MS, default 30000, must be >= 1 and no
	// larger than ResponseTimeoutMax.
	ResponseTimeout time.Duration
	// ResponseTimeoutMax is the largest responseTimeoutMs a workflow may carry.
	// Workflow import refuses a larger value; a stored workflow whose value
	// exceeds a bound lowered after import fails its callout rather than
	// being clamped. CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS, default 60000,
	// must be >= 1.
	ResponseTimeoutMax time.Duration
	// HandoverAllowance is what the owner allows a hand-over to another node
	// on top of (tries left × answer limit), and the last term of a callout's
	// deadline. CYODA_CALLOUT_HANDOVER_ALLOWANCE, default 30s, must be > 0.
	HandoverAllowance time.Duration
	// PassAllowance is how long a pass outlives its try's answer limit: the
	// margin for routing a callback and for clocks that differ between nodes.
	// CYODA_CALLOUT_PASS_ALLOWANCE, default 30s, must be > 0.
	PassAllowance time.Duration
	// JoinedResponseMaxBytes is the most a compute member's callback may
	// answer with while it holds its transaction's gate — the owner's next
	// move waits behind those bytes. An answer past it fails the callback with
	// 413 JOINED_RESPONSE_TOO_LARGE rather than being cut short.
	// CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES, default 10485760 (10 MiB),
	// must be > 0.
	JoinedResponseMaxBytes int
	// JoinedMaxWaiters is how many of a compute member's callbacks may queue
	// for one transaction behind the callback that holds it. Callbacks of one
	// transaction are served one at a time, so a member that fires many at once
	// buys no speed by it. Past the cap a callback is refused with
	// 503 TOO_MANY_JOINED_REQUESTS, retryable.
	//
	// It bounds the queue's LENGTH, not its bytes. The cap is read before a
	// callback's body is, so a refusal costs no buffer, but the reading
	// reserves nothing — callbacks that arrive together can all pass it — and
	// each then buffers its whole request, up to httpmw's compile-time 10 MiB,
	// before it queues. The request side has no setting, and the queue has no
	// byte ceiling: at this default, 10 MiB bodies reach a gigabyte for one
	// transaction. JoinedResponseMaxBytes bounds the answers, not these.
	// CYODA_CALLOUT_JOINED_MAX_WAITERS, default 128, must be > 0 — there is no
	// "unlimited" value, an unbounded queue being what the cap exists to
	// prevent.
	JoinedMaxWaiters int
}

type AdminConfig struct {
	Port        int
	BindAddress string
	// MetricsRequireAuth (CYODA_METRICS_REQUIRE_AUTH) makes bearer auth
	// on /metrics mandatory at startup. Coupled predicate with
	// MetricsBearerToken — startup fails if required but token is empty.
	// Default false; the Helm chart sets it true.
	MetricsRequireAuth bool
	// MetricsBearerToken (CYODA_METRICS_BEARER, with _FILE suffix
	// support) is the static Bearer token required on GET /metrics when
	// non-empty. /livez and /readyz stay unauth regardless.
	MetricsBearerToken string
}

type GRPCConfig struct {
	// BindAddress (CYODA_GRPC_BIND_ADDRESS) is the host the gRPC listener
	// binds, with the same form and loopback default as HTTPConfig.BindAddress.
	BindAddress       string
	Port              int
	KeepAliveInterval int // seconds
	KeepAliveTimeout  int // seconds
}

type IAMConfig struct {
	Mode           string
	MockUserID     string
	MockUserName   string
	MockTenantID   string
	MockTenantName string
	MockRoles      []string
	// MockKind is the spi.PrincipalKind (as a string — "user", "service", or
	// "system") assigned to the mock-mode default UserContext. CYODA_IAM_MOCK_KIND,
	// default "service": every mock-mode caller is a client, as every caller
	// is in jwt mode. "user" and "system" let local/CI setups exercise
	// user- or system-attributed code paths without standing up real JWT auth.
	// Any other value refuses to start (ValidateIAM).
	MockKind      string
	JWTSigningKey string // PEM-encoded RSA private key (CYODA_JWT_SIGNING_KEY)
	JWTIssuer     string // JWT issuer claim (CYODA_JWT_ISSUER)
	JWTAudience   string // Expected JWT audience (CYODA_JWT_AUDIENCE); empty disables aud check
	JWTExpiry     int    // Token expiry in seconds (CYODA_JWT_EXPIRY_SECONDS)
	RequireJWT    bool   // CYODA_REQUIRE_JWT — when true, refuses to start unless mode=jwt and signing key set

	// IAM feature-flag fields — passed through to auth.IAMFeatures via AuthIAMFeatures().
	// Individual fields document their own purpose; this block covers both
	// /oauth/keys/* (TrustedKey* + KeypairDefault*) and /clients (M2M*).
	TrustedKeyRegistrationEnabled bool
	TrustedKeyMaxPerTenant        int
	TrustedKeyMaxValidityDays     int
	TrustedKeyMaxJWKProperties    int
	KeypairDefaultValidityDays    int

	// AuthCacheReconcileInterval is the periodic KV-reconcile interval of
	// the per-node signing-key cache.
	// Jittered ±10% per tick; the fail-closed staleness bound is fixed at
	// 10× this value. CYODA_AUTH_CACHE_RECONCILE_INTERVAL, default 60s,
	// floor 1s.
	AuthCacheReconcileInterval time.Duration

	// M2MAdminRoleEnabled — see auth.IAMFeatures.M2MAdminRoleEnabled.
	// env CYODA_IAM_M2M_ADMIN_ROLE_ENABLED, default false.
	M2MAdminRoleEnabled bool

	// M2MClientMaxPerTenant — see auth.IAMFeatures.M2MClientMaxPerTenant.
	// env CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT, default 100; 0=unbounded.
	M2MClientMaxPerTenant int

	// TokenRequestsPerMinute limits each client's POST /tenants/{tenant}/oauth/token requests
	// on one node, across both grants; over it the answer is 429 slow_down.
	// env CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE, default 600; 0=unlimited.
	TokenRequestsPerMinute int

	// TokenMaxConcurrentSecretChecks bounds the bcrypt comparisons
	// POST /tenants/{tenant}/oauth/token runs at once on one node; a request that gets no slot
	// within 1 s answers 503. env CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS,
	// default runtime.GOMAXPROCS(0), the CPUs the process may use (it follows a
	// container CPU limit); at least 1.
	TokenMaxConcurrentSecretChecks int
}

// CORSConfig controls cross-origin resource sharing for the public HTTP
// surface. See cmd/cyoda/help/content/config/cors.md for full operator-facing
// documentation.
//
// Modes (mutually exclusive):
//   - Disabled: Enabled=false. Middleware is not installed; deployers
//     handle CORS at an upstream ingress. OPTIONS returns chi default 405.
//   - Wildcard: Wildcard=true (CYODA_CORS_ALLOWED_ORIGINS=*). The literal
//     "*" is emitted in Access-Control-Allow-Origin.
//   - Allowlist: AllowedOrigins is non-empty. Exact-match only.
//   - Loopback: Enabled=true and AllowedOrigins is empty and Wildcard is
//     false. Default mode. Allows http(s)://localhost, 127.0.0.1, [::1] on
//     any port.
type CORSConfig struct {
	Enabled        bool     // CYODA_CORS_ENABLED, default true
	Wildcard       bool     // derived: true iff CYODA_CORS_ALLOWED_ORIGINS=="*"
	AllowedOrigins []string // populated only in allowlist mode (Wildcard==false, len > 0)
}

func DefaultConfig() Config {
	// Resolve credential env vars first; _FILE paths take precedence over
	// the plain var when both are set. mustResolveSecretEnv panics if the
	// _FILE path is set but unreadable — that is a fatal startup misconfiguration.
	jwt := mustLoadJWTSettings()
	hmacSecret := envHexFromSecret("CYODA_HMAC_SECRET")
	metricsBearerToken := mustResolveSecretEnv("CYODA_METRICS_BEARER")

	// CYODA_STATS_GROUP_MAX defends against an operator setting the cap to
	// 0 or a negative value (e.g. via shell typo). Without the clamp the
	// value would propagate to plugin GroupedAggregator implementations
	// which interpret <=0 as "unbounded" (sqlite skips LIMIT, memory skips
	// the cardinality check) — silently disabling the cardinality
	// ceiling. Clamp to the documented default instead.
	statsGroupMax := envInt("CYODA_STATS_GROUP_MAX", 10000)
	if statsGroupMax <= 0 {
		statsGroupMax = 10000
	}
	maxSortKeys := envInt("CYODA_SEARCH_MAX_SORT_KEYS", 16)
	// A 0 or negative cap would 400 every sorted request (cap enforced by
	// resolveSortKeys); clamp to the documented default instead.
	if maxSortKeys <= 0 {
		maxSortKeys = 16
	}
	// Resolved ahead of the literal because the per-tenant in-flight cap
	// defaults to it (see SearchAsyncConfig.MaxPerTenant), so resizing the
	// pool resizes the cap with it. No clamp: an out-of-range value is a
	// hard startup error via ValidateSearchAsync, not something to guess at.
	asyncWorkers := envInt("CYODA_SEARCH_ASYNC_WORKERS", 8)

	return Config{
		HTTPPort:          envInt("CYODA_HTTP_PORT", 8080),
		ContextPath:       envString("CYODA_CONTEXT_PATH", "/api"),
		ErrorResponseMode: envString("CYODA_ERROR_RESPONSE_MODE", "sanitized"),
		MaxStateVisits:    envInt("CYODA_MAX_STATE_VISITS", 10),
		LogLevel:          envString("CYODA_LOG_LEVEL", "info"),
		Version:           "dev",
		GRPC: GRPCConfig{
			BindAddress:       envString("CYODA_GRPC_BIND_ADDRESS", "127.0.0.1"),
			Port:              envInt("CYODA_GRPC_PORT", 9090),
			KeepAliveInterval: envInt("CYODA_KEEPALIVE_INTERVAL", 10),
			KeepAliveTimeout:  envInt("CYODA_KEEPALIVE_TIMEOUT", 30),
		},
		CORS: func() CORSConfig {
			wildcard, origins := parseCORSAllowedOrigins(envString("CYODA_CORS_ALLOWED_ORIGINS", ""))
			return CORSConfig{
				Enabled:        envBool("CYODA_CORS_ENABLED", true),
				Wildcard:       wildcard,
				AllowedOrigins: origins,
			}
		}(),
		SearchSnapshotTTL:   envDuration("CYODA_SEARCH_SNAPSHOT_TTL", 1*time.Hour),
		SearchReapInterval:  envDuration("CYODA_SEARCH_REAP_INTERVAL", 5*time.Minute),
		ModelCacheLease:     envDuration("CYODA_MODEL_CACHE_LEASE", 5*time.Minute),
		OTelEnabled:         envBool("CYODA_OTEL_ENABLED", false),
		StorageBackend:      envString("CYODA_STORAGE_BACKEND", "memory"),
		ClockControlEnabled: envBool("CYODA_CLOCK_CONTROL_ENABLED", false),
		StatsGroupMax:       statsGroupMax,
		SearchMaxSortKeys:   maxSortKeys,
		SearchAsync: SearchAsyncConfig{
			Workers:      asyncWorkers,
			QueueLen:     envInt("CYODA_SEARCH_ASYNC_QUEUE", 256),
			MaxPerTenant: envInt("CYODA_SEARCH_ASYNC_MAX_PER_TENANT", asyncWorkers),
		},
		SearchJobHeartbeatInterval: envDuration("CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL", 15*time.Second),
		SearchJobStaleAfter:        envDuration("CYODA_SEARCH_JOB_STALE_AFTER", 5*time.Minute),
		SearchJobMaxAttempts:       envInt("CYODA_SEARCH_JOB_MAX_ATTEMPTS", 3),
		Admin: AdminConfig{
			Port:               envInt("CYODA_ADMIN_PORT", 9091),
			BindAddress:        envString("CYODA_ADMIN_BIND_ADDRESS", "127.0.0.1"),
			MetricsRequireAuth: envBool("CYODA_METRICS_REQUIRE_AUTH", false),
			MetricsBearerToken: metricsBearerToken,
		},
		StartupTimeout: envDuration("CYODA_STARTUP_TIMEOUT", 30*time.Second),
		IAM: IAMConfig{
			Mode:                           envString("CYODA_IAM_MODE", "mock"),
			MockUserID:                     "mock-user-001",
			MockUserName:                   "Mock User",
			MockTenantID:                   "mock-tenant",
			MockTenantName:                 "Mock Tenant",
			MockRoles:                      mockRolesFromEnv([]string{"ROLE_ADMIN", "ROLE_M2M"}),
			MockKind:                       envString("CYODA_IAM_MOCK_KIND", "service"),
			JWTSigningKey:                  jwt.SigningKeyPEM,
			JWTIssuer:                      jwt.Issuer,
			JWTAudience:                    jwt.Audience,
			JWTExpiry:                      jwt.ExpirySeconds,
			RequireJWT:                     envBool("CYODA_REQUIRE_JWT", false),
			TrustedKeyRegistrationEnabled:  envBool("CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED", false),
			TrustedKeyMaxPerTenant:         envInt("CYODA_IAM_TRUSTED_KEY_MAX_PER_TENANT", 10),
			TrustedKeyMaxValidityDays:      envInt("CYODA_IAM_TRUSTED_KEY_MAX_VALIDITY_DAYS", 365),
			TrustedKeyMaxJWKProperties:     envInt("CYODA_IAM_TRUSTED_KEY_MAX_JWK_PROPERTIES", 20),
			KeypairDefaultValidityDays:     envInt("CYODA_IAM_KEYPAIR_DEFAULT_VALIDITY_DAYS", 365),
			AuthCacheReconcileInterval:     envDuration("CYODA_AUTH_CACHE_RECONCILE_INTERVAL", 60*time.Second),
			M2MAdminRoleEnabled:            envBool("CYODA_IAM_M2M_ADMIN_ROLE_ENABLED", false),
			M2MClientMaxPerTenant:          envInt("CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT", 100),
			TokenRequestsPerMinute:         envInt("CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE", 600),
			TokenMaxConcurrentSecretChecks: envInt("CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS", runtime.GOMAXPROCS(0)),
		},
		Cluster: cluster.Config{
			// Enabled defaults false for easier onboarding — NOT because multi-node is
			// secondary. Cluster/HA correctness (tx-affinity, cross-node callback join,
			// proxy routing, peer failover) is a primary design target.
			// See .claude/rules/multi-node-primary.md.
			Enabled:                envBool("CYODA_CLUSTER_ENABLED", false),
			NodeID:                 envString("CYODA_NODE_ID", ""),
			NodeAddr:               envString("CYODA_NODE_ADDR", "http://localhost:8080"),
			GRPCNodeAddr:           envString("CYODA_GRPC_NODE_ADDR", ""),
			GossipAddr:             envString("CYODA_GOSSIP_ADDR", ":7946"),
			SeedNodes:              splitCSV(envString("CYODA_SEED_NODES", "")),
			StabilityWindow:        envDuration("CYODA_GOSSIP_STABILITY_WINDOW", 2*time.Second),
			ProxyTimeout:           envDuration("CYODA_PROXY_TIMEOUT", 30*time.Second),
			HMACSecret:             hmacSecret,
			DispatchWaitTimeout:    envDuration("CYODA_DISPATCH_WAIT_TIMEOUT", 5*time.Second),
			DispatchConnectTimeout: envDuration("CYODA_DISPATCH_CONNECT_TIMEOUT", 2*time.Second),
			// Test-only: allow the dispatch HTTP forwarder to target loopback peers.
			// Multi-node E2E fixtures run every node on 127.0.0.1; production leaves
			// this false so the SSRF guard stays active.
			DispatchAllowLoopback: envBool("CYODA_DISPATCH_ALLOW_LOOPBACK_FOR_TESTING", false),
		},
		Scheduler: SchedulerConfig{
			Enabled:           envBool("CYODA_SCHEDULER_ENABLED", true),
			ScanInterval:      envDuration("CYODA_SCHEDULER_SCAN_INTERVAL", time.Second),
			MaxRuns:           envInt("CYODA_SCHEDULER_MAX_RUNS", 8),
			MaxRunsPerTenant:  envInt("CYODA_SCHEDULER_MAX_RUNS_PER_TENANT", 4),
			HeartbeatInterval: envDuration("CYODA_SCHEDULER_HEARTBEAT_INTERVAL", 15*time.Second),
			StaleAfter:        envDuration("CYODA_SCHEDULER_STALE_AFTER", 2*time.Minute),
			MaxLostOwners:     envInt("CYODA_SCHEDULER_MAX_LOST_OWNERS", 3),
			RetryDelay:        envDuration("CYODA_SCHEDULER_RETRY_DELAY", 30*time.Second),
			RetryDelayMax:     envDuration("CYODA_SCHEDULER_RETRY_DELAY_MAX", 15*time.Minute),
			ShutdownDrain:     envDuration("CYODA_SCHEDULER_SHUTDOWN_DRAIN", 20*time.Second),
		},
		Callout: CalloutConfig{
			EndpointsFile:          envString("CYODA_CALLOUT_ENDPOINTS_FILE", ""),
			ReadyTimeout:           envMillis("CYODA_CALLOUT_READY_TIMEOUT_MS", 20*time.Second),
			FixedNumRetries:        envInt("CYODA_RETRY_FIXED_NUM_RETRIES", 3),
			ResponseTimeout:        envMillis("CYODA_CALLOUT_RESPONSE_TIMEOUT_MS", 30*time.Second),
			ResponseTimeoutMax:     envMillis("CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS", 60*time.Second),
			HandoverAllowance:      envDuration("CYODA_CALLOUT_HANDOVER_ALLOWANCE", 30*time.Second),
			PassAllowance:          envDuration("CYODA_CALLOUT_PASS_ALLOWANCE", 30*time.Second),
			JoinedResponseMaxBytes: envInt("CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES", 10485760),
			JoinedMaxWaiters:       envInt("CYODA_CALLOUT_JOINED_MAX_WAITERS", 128),
		},
		HTTP: HTTPConfig{
			BindAddress:       envString("CYODA_HTTP_BIND_ADDRESS", "127.0.0.1"),
			ReadHeaderTimeout: envDuration("CYODA_HTTP_READ_HEADER_TIMEOUT", 10*time.Second),
			ReadTimeout:       envDuration("CYODA_HTTP_READ_TIMEOUT", 5*time.Minute),
			WriteTimeout:      envDuration("CYODA_HTTP_WRITE_TIMEOUT", 0),
			IdleTimeout:       envDuration("CYODA_HTTP_IDLE_TIMEOUT", 120*time.Second),
			ServeGRPC:         envBool("CYODA_HTTP_SERVE_GRPC", false),
		},
	}
}

// mustLoadJWTSettings is LoadJWTSettings (the signing key honouring
// CYODA_JWT_SIGNING_KEY_FILE and accepting PEM or base64-encoded PEM, plus
// issuer, audience and expiry), panicking on error exactly as
// mustResolveSecretEnv does — a startup-fatal misconfiguration, not a runtime
// condition.
func mustLoadJWTSettings() JWTSettings {
	s, err := LoadJWTSettings()
	if err != nil {
		panic(fmt.Sprintf("config: %v", err))
	}
	return s
}

// envHexFromSecret resolves the raw value for a hex credential via
// mustResolveSecretEnv (honouring <name>_FILE), then decodes hex.
// Falls back to raw bytes if the value is not valid hex.
func envHexFromSecret(key string) []byte {
	v := mustResolveSecretEnv(key)
	if v == "" {
		return nil
	}
	b, err := hex.DecodeString(v)
	if err != nil {
		// Fall back to raw bytes if not valid hex
		return []byte(v)
	}
	return b
}

func envString(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v, ok := os.LookupEnv(key); ok {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v, ok := os.LookupEnv(key); ok {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

// envMillis parses an env var as an integer number of milliseconds and returns
// it as a time.Duration. Falls back to def if the variable is unset or not a
// valid integer.
func envMillis(name string, def time.Duration) time.Duration {
	s := os.Getenv(name)
	if s == "" {
		return def
	}
	ms, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return time.Duration(ms) * time.Millisecond
}

// mockRolesFromEnv parses CYODA_IAM_MOCK_ROLES and falls back to the
// given defaults if unset. If the variable is *set but resolves to zero
// entries* (empty string, only whitespace, only commas), we emit a WARN:
// silently granting the admin default in that case would mask an operator
// misconfiguration — they clearly intended to restrict the mock user.
func mockRolesFromEnv(fallback []string) []string {
	const key = "CYODA_IAM_MOCK_ROLES"
	raw, ok := os.LookupEnv(key)
	if !ok {
		return fallback
	}
	parts := splitCSV(raw)
	if len(parts) == 0 {
		slog.Warn("ignored empty role override, using defaults",
			"pkg", "app",
			"key", key,
			"rawValue", raw,
			"defaults", fallback,
		)
		return fallback
	}
	return parts
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// parseCORSAllowedOrigins parses the CYODA_CORS_ALLOWED_ORIGINS env var.
// Returns wildcard=true iff the value is exactly "*". Otherwise returns the
// comma-separated list with whitespace trimmed; semantic validation is in
// ValidateCORS — empty-after-trim entries are deliberately preserved so
// that ValidateCORS can reject them with a clear error per the spec
// ("Reject empty entries — leading/trailing commas, double commas,
// whitespace-only entries error out").
// An empty raw value yields wildcard=false, origins=nil (loopback mode).
func parseCORSAllowedOrigins(raw string) (wildcard bool, origins []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, nil
	}
	if raw == "*" {
		return true, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return false, out
}

// Mode returns a human-readable label describing the CORS mode this config
// resolves to. Values: "disabled", "loopback", "wildcard", "allowlist".
func (c CORSConfig) Mode() string {
	switch {
	case !c.Enabled:
		return "disabled"
	case c.Wildcard:
		return "wildcard"
	case len(c.AllowedOrigins) == 0:
		return "loopback"
	default:
		return "allowlist"
	}
}

// ValidateCORS verifies the CORS configuration. Checked by Config.Validate at
// startup, and returns an error for any invalid origin or mode combination.
// A non-nil return causes the binary to slog the error and os.Exit(1).
//
// Validation rules (full set):
//   - Wildcard==true and AllowedOrigins non-empty is a programming error
//     (parser rejects this earlier; defensive check here).
//   - Each origin in AllowedOrigins must be a valid RFC 6454 origin:
//     scheme + host + optional non-default port; no userinfo, path,
//     query, fragment, or trailing slash; lowercase scheme and host;
//     no non-ASCII characters in host (use punycode); not the literal
//     string "null"; not the literal "*" (use Wildcard mode).
func ValidateCORS(c CORSConfig) error {
	if !c.Enabled {
		return nil
	}
	if c.Wildcard && len(c.AllowedOrigins) > 0 {
		return fmt.Errorf("CYODA_CORS_ALLOWED_ORIGINS: wildcard \"*\" cannot be combined with explicit origins")
	}
	for _, o := range c.AllowedOrigins {
		if err := validateCORSOrigin(o); err != nil {
			return fmt.Errorf("CYODA_CORS_ALLOWED_ORIGINS: %w", err)
		}
	}
	return nil
}

// validateCORSOrigin returns nil iff o is a well-formed origin acceptable
// in the allowlist. Rejection rules per spec §"Allowlist normalization
// and validation". Checked by Config.Validate at startup, never on the hot path.
func validateCORSOrigin(o string) error {
	if strings.TrimSpace(o) == "" {
		return fmt.Errorf("origin %q: empty entry not allowed", o)
	}
	if o == "null" {
		return fmt.Errorf("origin %q: literal \"null\" is not a valid allowlist entry", o)
	}
	if o == "*" || strings.Contains(o, "*") {
		return fmt.Errorf("origin %q: wildcard/glob is not supported; use CYODA_CORS_ALLOWED_ORIGINS=* for unrestricted mode", o)
	}
	// url.Parse normalises the scheme to lowercase, so we must check the
	// raw string before parsing to catch uppercase schemes.
	if idx := strings.Index(o, "://"); idx > 0 {
		rawScheme := o[:idx]
		if rawScheme != strings.ToLower(rawScheme) {
			return fmt.Errorf("origin %q: scheme must be lowercase", o)
		}
	}
	u, err := url.Parse(o)
	if err != nil {
		return fmt.Errorf("origin %q: failed to parse: %w", o, err)
	}
	if u.Scheme == "" {
		return fmt.Errorf("origin %q: missing scheme (must be http or https)", o)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("origin %q: invalid scheme %q (must be http or https)", o, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("origin %q: missing host", o)
	}
	if host != strings.ToLower(host) {
		return fmt.Errorf("origin %q: host must be lowercase", o)
	}
	if strings.HasPrefix(host, "0x") || strings.HasPrefix(host, "0X") {
		return fmt.Errorf("origin %q: hex-encoded IPv4 host (%q) is not a canonical origin form", o, host)
	}
	if !isASCII(host) {
		return fmt.Errorf("origin %q: has non-ASCII host; convert to punycode (e.g. xn--…) before configuring", o)
	}
	if u.User != nil {
		return fmt.Errorf("origin %q: userinfo is not allowed", o)
	}
	if u.Path != "" {
		return fmt.Errorf("origin %q: path component (including trailing slash) is not allowed", o)
	}
	if u.RawQuery != "" {
		return fmt.Errorf("origin %q: query component is not allowed", o)
	}
	if u.Fragment != "" {
		return fmt.Errorf("origin %q: fragment is not allowed", o)
	}
	if port := u.Port(); port != "" {
		if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
			return fmt.Errorf("origin %q: default port (:%s) must be omitted", o, port)
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("origin %q: port %q is not a valid TCP port (1-65535)", o, port)
		}
	}
	return nil
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > 0x7F {
			return false
		}
	}
	return true
}

// Validate enforces the config invariants App.New's own wiring depends on.
//
// It lives here, and is called by New itself, because the dependency is
// New's: it builds the async-search worker pool straight from
// cfg.SearchAsync, and NewWorkerPool deliberately does not validate (a
// negative QueueLen panics inside make(chan jobFunc, n)), while
// cfg.SearchJobHeartbeatInterval reaches a time.NewTicker that panics on a
// non-positive duration. Checking only in cmd/cyoda/main.go left every
// in-process embedder of app.New — internal/e2e included — outside the
// guard. Config is a QA'd artefact rather than untrusted input, so this is
// an invariant held where it is relied on, not input hardening.
//
// The binary calls Validate in cmd/cyoda/main.go, before printing the
// startup banner, and app.New calls it again. An invalid config exits in
// main before New is ever reached, so the error is reported once. Each
// validator's error names its offending CYODA_* setting.
func (c Config) Validate() error {
	if err := ValidateGRPCKeepAlive(c.GRPC); err != nil {
		return err
	}
	if err := ValidateSearchAsync(c.SearchAsync); err != nil {
		return err
	}
	if err := ValidateSearchJobHeartbeat(c.SearchJobHeartbeatInterval); err != nil {
		return err
	}
	if err := ValidateSearchSnapshot(c.SearchSnapshotTTL, c.SearchReapInterval); err != nil {
		return err
	}
	if err := ValidateSearchJobStaleAfter(c.SearchJobStaleAfter, c.SearchJobHeartbeatInterval); err != nil {
		return err
	}
	if err := ValidateSearchJobMaxAttempts(c.SearchJobMaxAttempts); err != nil {
		return err
	}
	if err := ValidateCallout(c.Callout); err != nil {
		return err
	}
	if err := ValidateDispatch(c.Cluster); err != nil {
		return err
	}
	if err := ValidateScheduler(c.Scheduler); err != nil {
		return err
	}
	if err := ValidateHTTP(c.HTTP); err != nil {
		return err
	}
	if err := ValidateIAM(c.IAM); err != nil {
		return err
	}
	return ValidateCORS(c.CORS)
}

// ValidateGRPCKeepAlive rejects a keep-alive interval or timeout that is not
// positive. Both drive tickers and transport deadlines; zero or negative would
// panic the ticker or disable eviction, neither of which is a configuration
// anyone means. Config is a QA'd artefact: an invalid value is a startup error.
func ValidateGRPCKeepAlive(c GRPCConfig) error {
	if c.KeepAliveInterval <= 0 {
		return fmt.Errorf("CYODA_KEEPALIVE_INTERVAL must be >= 1 (seconds), got %d", c.KeepAliveInterval)
	}
	if c.KeepAliveTimeout <= 0 {
		return fmt.Errorf("CYODA_KEEPALIVE_TIMEOUT must be >= 1 (seconds), got %d", c.KeepAliveTimeout)
	}
	return nil
}

// ValidateSearchAsync enforces startup-time correctness for the
// async-search worker pool sizing. Checked by Config.Validate at startup;
// a non-nil return causes the binary to slog the error and os.Exit(1).
//
// Config is a QA'd artefact, not runtime input: an invalid value is a hard
// error here rather than silently clamped to the default the way
// CYODA_STATS_GROUP_MAX / CYODA_SEARCH_MAX_SORT_KEYS are (those predate
// this policy). Workers < 1 would start a pool with zero goroutines
// draining the queue — every Submit would eventually return ErrQueueFull
// once the buffer fills, with nothing ever running. QueueLen < 0 panics
// inside make(chan jobFunc, n). MaxPerTenant < 0 is neither a cap nor the
// documented disable sentinel (0), so it is rejected rather than guessed at.
func ValidateSearchAsync(c SearchAsyncConfig) error {
	if c.Workers < 1 {
		return fmt.Errorf("CYODA_SEARCH_ASYNC_WORKERS must be >= 1, got %d", c.Workers)
	}
	if c.QueueLen < 0 {
		return fmt.Errorf("CYODA_SEARCH_ASYNC_QUEUE must be >= 0, got %d", c.QueueLen)
	}
	if c.MaxPerTenant < 0 {
		return fmt.Errorf("CYODA_SEARCH_ASYNC_MAX_PER_TENANT must be >= 0 (0 disables the cap), got %d", c.MaxPerTenant)
	}
	return nil
}

// ValidateSearchJobHeartbeat enforces startup-time correctness for
// CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL. Checked by Config.Validate at
// startup; a non-nil return causes the binary to slog the error and
// os.Exit(1).
//
// Config is a QA'd artefact, not runtime input: a non-positive interval is a
// hard startup error rather than silently clamped to the default, matching
// ValidateSearchAsync's policy. time.NewTicker panics on a non-positive
// duration, so this guards a startup crash, not just a slow default.
func ValidateSearchJobHeartbeat(interval time.Duration) error {
	if interval <= 0 {
		return fmt.Errorf("CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL must be > 0, got %s", interval)
	}
	return nil
}

// ValidateSearchSnapshot rejects a non-positive snapshot TTL or reap
// interval. A finished job is readable for the TTL, and its expirationDate
// reports it, so a non-positive one has no meaning. time.NewTicker panics on
// a non-positive reap interval.
func ValidateSearchSnapshot(ttl, reapInterval time.Duration) error {
	if ttl <= 0 {
		return fmt.Errorf("CYODA_SEARCH_SNAPSHOT_TTL must be > 0, got %s", ttl)
	}
	if reapInterval <= 0 {
		return fmt.Errorf("CYODA_SEARCH_REAP_INTERVAL must be > 0, got %s", reapInterval)
	}
	return nil
}

// staleAfterMinMultiple is the minimum multiple of the heartbeat interval
// CYODA_SEARCH_JOB_STALE_AFTER must dominate by. A stale-job claim is a
// takeover: it fails a job whose owning executor may simply be about to
// heartbeat again. Requiring several missed ticks' worth of headroom before
// staleness kicks in keeps ordinary scheduling jitter (GC pause, a busy
// worker pool, a slow ticker) from reading as a dead executor.
const staleAfterMinMultiple = 4

// ValidateSearchJobStaleAfter enforces startup-time correctness for
// CYODA_SEARCH_JOB_STALE_AFTER against CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL.
// Checked by Config.Validate at startup, after ValidateSearchJobHeartbeat
// has already rejected a non-positive interval; a non-nil return causes
// the binary to slog the error and os.Exit(1).
//
// Config is a QA'd artefact: the interval « staleAfter invariant
// (spi.AsyncSearchStore.ClaimStale's doc comment) is made mechanically
// checkable here rather than left as a documentation-only convention —
// staleAfter < 4×interval is a hard startup error, not silently accepted.
func ValidateSearchJobStaleAfter(staleAfter, interval time.Duration) error {
	minStale := staleAfterMinMultiple * interval
	if staleAfter < minStale {
		return fmt.Errorf("CYODA_SEARCH_JOB_STALE_AFTER must be >= %d x CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL (%s, given interval=%s), got %s",
			staleAfterMinMultiple, minStale, interval, staleAfter)
	}
	return nil
}

// ValidateSearchJobMaxAttempts rejects a cap below 1. Config is a QA'd
// artefact: an invalid value is a hard startup error, not a clamp. A cap of 1
// disables re-execution (a job is failed on its first executor loss);
// anything below 1 would fail a job before it ever ran.
func ValidateSearchJobMaxAttempts(n int) error {
	if n < 1 {
		return fmt.Errorf("CYODA_SEARCH_JOB_MAX_ATTEMPTS must be >= 1, got %d", n)
	}
	return nil
}

// ValidateCallout rejects callout settings no callout could be run under.
// Config is a QA'd artefact: an out-of-range value is a hard startup error,
// not a clamp. A default answer limit above the upper bound is rejected
// because import would then refuse a workflow that merely spells out the
// default.
func ValidateCallout(c CalloutConfig) error {
	if c.FixedNumRetries < 0 {
		return fmt.Errorf("CYODA_RETRY_FIXED_NUM_RETRIES must be >= 0, got %d", c.FixedNumRetries)
	}
	if c.ResponseTimeout < time.Millisecond {
		return fmt.Errorf("CYODA_CALLOUT_RESPONSE_TIMEOUT_MS must be >= 1, got %d", c.ResponseTimeout.Milliseconds())
	}
	if c.ResponseTimeoutMax < time.Millisecond {
		return fmt.Errorf("CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS must be >= 1, got %d", c.ResponseTimeoutMax.Milliseconds())
	}
	if c.ResponseTimeout > c.ResponseTimeoutMax {
		return fmt.Errorf("CYODA_CALLOUT_RESPONSE_TIMEOUT_MS (%d) must not exceed CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS (%d)",
			c.ResponseTimeout.Milliseconds(), c.ResponseTimeoutMax.Milliseconds())
	}
	if c.ReadyTimeout < time.Millisecond {
		return fmt.Errorf("CYODA_CALLOUT_READY_TIMEOUT_MS must be >= 1, got %d", c.ReadyTimeout.Milliseconds())
	}
	if c.HandoverAllowance <= 0 {
		return fmt.Errorf("CYODA_CALLOUT_HANDOVER_ALLOWANCE must be > 0, got %s", c.HandoverAllowance)
	}
	if c.PassAllowance <= 0 {
		return fmt.Errorf("CYODA_CALLOUT_PASS_ALLOWANCE must be > 0, got %s", c.PassAllowance)
	}
	if c.JoinedResponseMaxBytes <= 0 {
		return fmt.Errorf("CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES must be > 0, got %d", c.JoinedResponseMaxBytes)
	}
	if c.JoinedMaxWaiters <= 0 {
		return fmt.Errorf("CYODA_CALLOUT_JOINED_MAX_WAITERS must be > 0, got %d", c.JoinedMaxWaiters)
	}
	return nil
}

// ValidateDispatch rejects peer-call durations that cannot be honoured. The
// patience may be zero (waiting disabled) but not negative; the connect
// timeout bounds a network call and must be positive; the proxy timeout
// bounds a proxied request, a platform clock confirmation round and each
// status ask of the cluster status read (half of it the database check), and
// must be positive. They are checked whether or not clustering is enabled: a value
// that would fail the moment clustering is switched on is a configuration
// error today.
func ValidateDispatch(c cluster.Config) error {
	if c.DispatchWaitTimeout < 0 {
		return fmt.Errorf("CYODA_DISPATCH_WAIT_TIMEOUT must not be negative (0 disables waiting), got %s", c.DispatchWaitTimeout)
	}
	if c.DispatchConnectTimeout <= 0 {
		return fmt.Errorf("CYODA_DISPATCH_CONNECT_TIMEOUT must be > 0, got %s", c.DispatchConnectTimeout)
	}
	if c.ProxyTimeout <= 0 {
		return fmt.Errorf("CYODA_PROXY_TIMEOUT must be > 0, got %s", c.ProxyTimeout)
	}
	return nil
}

// ValidateScheduler rejects scheduler settings no scheduler could run under.
// Config is a QA'd artefact: an out-of-range value is a startup error, not a
// clamp. STALE_AFTER must leave the watchdog room for one slow or failed
// heartbeat, so it grows with the heartbeat interval.
func ValidateScheduler(c SchedulerConfig) error {
	if c.ScanInterval <= 0 {
		return fmt.Errorf("CYODA_SCHEDULER_SCAN_INTERVAL must be > 0, got %s", c.ScanInterval)
	}
	if c.MaxRuns < 1 {
		return fmt.Errorf("CYODA_SCHEDULER_MAX_RUNS must be >= 1, got %d", c.MaxRuns)
	}
	if c.MaxRunsPerTenant < 1 || c.MaxRunsPerTenant > c.MaxRuns {
		return fmt.Errorf("CYODA_SCHEDULER_MAX_RUNS_PER_TENANT must be between 1 and CYODA_SCHEDULER_MAX_RUNS (%d), got %d",
			c.MaxRuns, c.MaxRunsPerTenant)
	}
	if c.HeartbeatInterval <= 0 {
		return fmt.Errorf("CYODA_SCHEDULER_HEARTBEAT_INTERVAL must be > 0, got %s", c.HeartbeatInterval)
	}
	if minStale := scheduler.MinStaleAfter(c.HeartbeatInterval); c.StaleAfter < minStale {
		return fmt.Errorf("CYODA_SCHEDULER_STALE_AFTER must be >= 50s + 3 x CYODA_SCHEDULER_HEARTBEAT_INTERVAL (%s, given interval=%s), got %s",
			minStale, c.HeartbeatInterval, c.StaleAfter)
	}
	if c.MaxLostOwners < 1 {
		return fmt.Errorf("CYODA_SCHEDULER_MAX_LOST_OWNERS must be >= 1, got %d", c.MaxLostOwners)
	}
	if c.RetryDelay <= 0 {
		return fmt.Errorf("CYODA_SCHEDULER_RETRY_DELAY must be > 0, got %s", c.RetryDelay)
	}
	if c.RetryDelayMax < c.RetryDelay {
		return fmt.Errorf("CYODA_SCHEDULER_RETRY_DELAY_MAX must be >= CYODA_SCHEDULER_RETRY_DELAY (%s), got %s",
			c.RetryDelay, c.RetryDelayMax)
	}
	if c.ShutdownDrain < 0 {
		return fmt.Errorf("CYODA_SCHEDULER_SHUTDOWN_DRAIN must be >= 0, got %s", c.ShutdownDrain)
	}
	return nil
}

// ValidateHTTP rejects a negative timeout; zero means disabled. The fields
// are walked as a slice, not a map, so that a config with more than one
// negative value always names the same one — a map's iteration order would
// make the startup error differ between runs of the same binary on the same
// configuration.
func ValidateHTTP(c HTTPConfig) error {
	for _, f := range []struct {
		name string
		d    time.Duration
	}{
		{"CYODA_HTTP_READ_HEADER_TIMEOUT", c.ReadHeaderTimeout},
		{"CYODA_HTTP_READ_TIMEOUT", c.ReadTimeout},
		{"CYODA_HTTP_WRITE_TIMEOUT", c.WriteTimeout},
		{"CYODA_HTTP_IDLE_TIMEOUT", c.IdleTimeout},
	} {
		if f.d < 0 {
			return fmt.Errorf("%s must not be negative, got %s", f.name, f.d)
		}
	}
	return nil
}

// ValidateIAM enforces startup-time IAM correctness. When CYODA_REQUIRE_JWT
// is set, mock mode is rejected and the signing key must be present. In JWT
// mode (regardless of RequireJWT) IAMFeatures are validated so that invalid
// env values for TrustedKeyMaxPerTenant, MaxValidityDays, etc. fail startup
// rather than being silently ignored. Called from Config.Validate, which New
// runs before wiring auth.
func ValidateIAM(iam IAMConfig) error {
	// RequireJWT demands jwt mode — reject mock so a misconfigured Helm deploy
	// can never silently fall back to unauthenticated access.
	if iam.RequireJWT && iam.Mode != "jwt" {
		return fmt.Errorf("CYODA_REQUIRE_JWT=true but CYODA_IAM_MODE=%q (expected \"jwt\")", iam.Mode)
	}
	// Only these two modes exist. app.New wires JWT auth for "jwt" and mock
	// auth for anything else, so an unrecognised value (a typo, a different
	// case) would otherwise run every request as the mock admin.
	if iam.Mode != "mock" && iam.Mode != "jwt" {
		return fmt.Errorf("CYODA_IAM_MODE=%q is not supported (expected \"mock\" or \"jwt\")", iam.Mode)
	}
	// Unconditional: a bad mock kind is a config error in any mode. app.New
	// casts it to the mock principal's kind unchecked.
	switch spi.PrincipalKind(iam.MockKind) {
	case spi.PrincipalUser, spi.PrincipalService, spi.PrincipalSystem:
	default:
		return fmt.Errorf("CYODA_IAM_MOCK_KIND=%q is not supported (expected \"user\", \"service\" or \"system\")", iam.MockKind)
	}
	// Unconditional: a bad explicit interval is a config error in any mode.
	if iam.AuthCacheReconcileInterval < time.Second {
		return fmt.Errorf("CYODA_AUTH_CACHE_RECONCILE_INTERVAL must be >= 1s, got %s", iam.AuthCacheReconcileInterval)
	}
	if iam.TokenRequestsPerMinute < 0 {
		return fmt.Errorf("CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE must be >= 0 (0 = unlimited), got %d", iam.TokenRequestsPerMinute)
	}
	if iam.TokenMaxConcurrentSecretChecks < 1 {
		return fmt.Errorf("CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS must be >= 1, got %d", iam.TokenMaxConcurrentSecretChecks)
	}
	// Mock mode needs no further validation.
	if iam.Mode == "mock" {
		return nil
	}
	// JWT mode: signing-key presence gated on RequireJWT; feature validation
	// is unconditional so misconfigured env values fail at startup.
	if iam.RequireJWT && iam.JWTSigningKey == "" {
		return fmt.Errorf("CYODA_REQUIRE_JWT=true but CYODA_JWT_SIGNING_KEY is empty")
	}
	if err := iam.AuthIAMFeatures().Validate(); err != nil {
		return fmt.Errorf("IAM features validation: %w", err)
	}
	return nil
}

// AuthIAMFeatures projects the new IAM-feature fields out of IAMConfig
// into the auth-package value struct.
func (c IAMConfig) AuthIAMFeatures() auth.IAMFeatures {
	return auth.IAMFeatures{
		TrustedKeyRegistrationEnabled: c.TrustedKeyRegistrationEnabled,
		TrustedKeyMaxPerTenant:        c.TrustedKeyMaxPerTenant,
		TrustedKeyMaxValidityDays:     c.TrustedKeyMaxValidityDays,
		TrustedKeyMaxJWKProperties:    c.TrustedKeyMaxJWKProperties,
		KeypairDefaultValidityDays:    c.KeypairDefaultValidityDays,
		M2MAdminRoleEnabled:           c.M2MAdminRoleEnabled,
		M2MClientMaxPerTenant:         c.M2MClientMaxPerTenant,
	}
}
