package app_test

import (
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/cmd/cyoda/help"
)

// preConfigVars are root vars that DefaultConfig() does not populate — either
// because they are read outside it (profile loader, banner suppression) or
// because they belong to a different binary entirely (the compute-test-client,
// which is not part of the server's app.Config). Their table defaults can't be
// bound to a Config field, so they are exempt from the coverage assertion.
var preConfigVars = map[string]bool{
	"CYODA_PROFILES":              true, // read in app/envfiles.go before DefaultConfig() runs
	"CYODA_SUPPRESS_BANNER":       true, // read directly in cmd/cyoda/main.go
	"CYODA_COMPUTE_GRPC_ENDPOINT": true, // compute-test-client side, not app.Config
	"CYODA_COMPUTE_CLIENT_ID":     true, // compute-test-client side, not app.Config
	"CYODA_COMPUTE_TENANT_ID":     true, // compute-test-client side, not app.Config
	"CYODA_COMPUTE_CLIENT_SECRET": true, // compute-test-client side, not app.Config
	"CYODA_COMPUTE_HTTP_BASE":     true, // compute-test-client side, not app.Config
}

// durComponentRe splits a time.Duration.String() output into its
// (value, unit) components, e.g. "1h0m0s" -> [{1 h} {0 m} {0 s}].
var durComponentRe = regexp.MustCompile(`(\d+)(h|ms|µs|ns|m|s)`)

// TestRenderDuration_Microseconds guards the microsecond unit token: Go's
// time.Duration.String() spells microseconds "µs" (U+00B5), not "us", so the
// component regex must match "µs" or a whole-microsecond duration renders to "".
// Latent for current config defaults (none are sub-millisecond) but correct.
func TestRenderDuration_Microseconds(t *testing.T) {
	if got := renderDuration(500 * time.Microsecond); got != "500µs" {
		t.Errorf("renderDuration(500µs) = %q, want \"500µs\"", got)
	}
}

// renderDuration normalizes time.Duration.String() to the canonical form used
// by the root ConfigVar table: trailing zero-value unit components are
// dropped (e.g. "5m0s" -> "5m", "1h0m0s" -> "1h"), but a duration that isn't a
// whole multiple of its largest unit is left as Go renders it (e.g. "1m30s").
func renderDuration(d time.Duration) string {
	matches := durComponentRe.FindAllStringSubmatch(d.String(), -1)
	end := len(matches)
	for end > 1 {
		v, _ := strconv.Atoi(matches[end-1][1])
		if v != 0 {
			break
		}
		end--
	}
	var sb strings.Builder
	for i := 0; i < end; i++ {
		sb.WriteString(matches[i][1])
		sb.WriteString(matches[i][2])
	}
	return sb.String()
}

// renderMillis renders a time.Duration stored from an integer-milliseconds
// env var (every integer-milliseconds var) back to its millisecond count,
// matching the table's "5000" form rather than Duration.String()'s "5s".
func renderMillis(d time.Duration) string {
	return strconv.FormatInt(int64(d/time.Millisecond), 10)
}

// renderGOMAXPROCS renders a default computed as runtime.GOMAXPROCS(0) as
// the table spells it, "GOMAXPROCS"; any other value as the integer, so a
// fixed default in config.go still fails the binding.
func renderGOMAXPROCS(n int) string {
	if n == runtime.GOMAXPROCS(0) {
		return "GOMAXPROCS"
	}
	return strconv.Itoa(n)
}

// defaultFor maps each root var to the rendered default DefaultConfig()
// yields under an empty env. Every non-preConfig root var MUST have an
// entry — the coverage assertion below enforces it.
func defaultFor(c app.Config) map[string]string {
	return map[string]string{
		// --- server ---
		"CYODA_HTTP_PORT":                strconv.Itoa(c.HTTPPort),
		"CYODA_HTTP_BIND_ADDRESS":        c.HTTP.BindAddress,
		"CYODA_HTTP_READ_HEADER_TIMEOUT": renderDuration(c.HTTP.ReadHeaderTimeout),
		"CYODA_HTTP_READ_TIMEOUT":        renderDuration(c.HTTP.ReadTimeout),
		"CYODA_HTTP_WRITE_TIMEOUT":       renderDuration(c.HTTP.WriteTimeout),
		"CYODA_HTTP_IDLE_TIMEOUT":        renderDuration(c.HTTP.IdleTimeout),
		"CYODA_HTTP_SERVE_GRPC":          strconv.FormatBool(c.HTTP.ServeGRPC),
		"CYODA_CONTEXT_PATH":             c.ContextPath,
		"CYODA_ERROR_RESPONSE_MODE":      c.ErrorResponseMode,
		"CYODA_LOG_LEVEL":                c.LogLevel,
		"CYODA_STARTUP_TIMEOUT":          renderDuration(c.StartupTimeout),
		"CYODA_MAX_STATE_VISITS":         strconv.Itoa(c.MaxStateVisits),
		"CYODA_MODEL_CACHE_LEASE":        renderDuration(c.ModelCacheLease),
		"CYODA_STORAGE_BACKEND":          c.StorageBackend,
		"CYODA_CLOCK_CONTROL_ENABLED":    strconv.FormatBool(c.ClockControlEnabled),

		// --- admin ---
		"CYODA_ADMIN_PORT":           strconv.Itoa(c.Admin.Port),
		"CYODA_ADMIN_BIND_ADDRESS":   c.Admin.BindAddress,
		"CYODA_METRICS_REQUIRE_AUTH": strconv.FormatBool(c.Admin.MetricsRequireAuth),
		"CYODA_METRICS_BEARER":       "", // secret
		"CYODA_OTEL_ENABLED":         strconv.FormatBool(c.OTelEnabled),

		// --- search ---
		"CYODA_SEARCH_SNAPSHOT_TTL":           renderDuration(c.SearchSnapshotTTL),
		"CYODA_SEARCH_REAP_INTERVAL":          renderDuration(c.SearchReapInterval),
		"CYODA_SEARCH_MAX_SORT_KEYS":          strconv.Itoa(c.SearchMaxSortKeys),
		"CYODA_STATS_GROUP_MAX":               strconv.Itoa(c.StatsGroupMax),
		"CYODA_SEARCH_ASYNC_WORKERS":          strconv.Itoa(c.SearchAsync.Workers),
		"CYODA_SEARCH_ASYNC_QUEUE":            strconv.Itoa(c.SearchAsync.QueueLen),
		"CYODA_SEARCH_ASYNC_MAX_PER_TENANT":   strconv.Itoa(c.SearchAsync.MaxPerTenant),
		"CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL": renderDuration(c.SearchJobHeartbeatInterval),
		"CYODA_SEARCH_JOB_STALE_AFTER":        renderDuration(c.SearchJobStaleAfter),
		"CYODA_SEARCH_JOB_MAX_ATTEMPTS":       strconv.Itoa(c.SearchJobMaxAttempts),

		// --- cluster ---
		"CYODA_CLUSTER_ENABLED":          strconv.FormatBool(c.Cluster.Enabled),
		"CYODA_NODE_ID":                  c.Cluster.NodeID,
		"CYODA_NODE_ADDR":                c.Cluster.NodeAddr,
		"CYODA_GRPC_NODE_ADDR":           c.Cluster.GRPCNodeAddr,
		"CYODA_GOSSIP_ADDR":              c.Cluster.GossipAddr,
		"CYODA_GOSSIP_STABILITY_WINDOW":  renderDuration(c.Cluster.StabilityWindow),
		"CYODA_SEED_NODES":               strings.Join(c.Cluster.SeedNodes, ","),
		"CYODA_HMAC_SECRET":              "", // secret
		"CYODA_PROXY_TIMEOUT":            renderDuration(c.Cluster.ProxyTimeout),
		"CYODA_DISPATCH_WAIT_TIMEOUT":    renderDuration(c.Cluster.DispatchWaitTimeout),
		"CYODA_DISPATCH_CONNECT_TIMEOUT": renderDuration(c.Cluster.DispatchConnectTimeout),
		"CYODA_KEEPALIVE_INTERVAL":       strconv.Itoa(c.GRPC.KeepAliveInterval),
		"CYODA_KEEPALIVE_TIMEOUT":        strconv.Itoa(c.GRPC.KeepAliveTimeout),

		// --- auth ---
		"CYODA_IAM_MODE":                               c.IAM.Mode,
		"CYODA_IAM_MOCK_ROLES":                         strings.Join(c.IAM.MockRoles, ","),
		"CYODA_IAM_MOCK_KIND":                          c.IAM.MockKind,
		"CYODA_JWT_SIGNING_KEY":                        "", // secret
		"CYODA_JWT_ISSUER":                             c.IAM.JWTIssuer,
		"CYODA_JWT_AUDIENCE":                           c.IAM.JWTAudience,
		"CYODA_JWT_EXPIRY_SECONDS":                     strconv.Itoa(c.IAM.JWTExpiry),
		"CYODA_REQUIRE_JWT":                            strconv.FormatBool(c.IAM.RequireJWT),
		"CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED":   strconv.FormatBool(c.IAM.TrustedKeyRegistrationEnabled),
		"CYODA_IAM_TRUSTED_KEY_MAX_PER_TENANT":         strconv.Itoa(c.IAM.TrustedKeyMaxPerTenant),
		"CYODA_IAM_TRUSTED_KEY_MAX_VALIDITY_DAYS":      strconv.Itoa(c.IAM.TrustedKeyMaxValidityDays),
		"CYODA_IAM_TRUSTED_KEY_MAX_JWK_PROPERTIES":     strconv.Itoa(c.IAM.TrustedKeyMaxJWKProperties),
		"CYODA_IAM_KEYPAIR_DEFAULT_VALIDITY_DAYS":      strconv.Itoa(c.IAM.KeypairDefaultValidityDays),
		"CYODA_IAM_M2M_ADMIN_ROLE_ENABLED":             strconv.FormatBool(c.IAM.M2MAdminRoleEnabled),
		"CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT":          strconv.Itoa(c.IAM.M2MClientMaxPerTenant),
		"CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE":          strconv.Itoa(c.IAM.TokenRequestsPerMinute),
		"CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS": renderGOMAXPROCS(c.IAM.TokenMaxConcurrentSecretChecks),
		"CYODA_AUTH_CACHE_RECONCILE_INTERVAL":          renderDuration(c.IAM.AuthCacheReconcileInterval),

		// --- cors ---
		"CYODA_CORS_ENABLED":         strconv.FormatBool(c.CORS.Enabled),
		"CYODA_CORS_ALLOWED_ORIGINS": strings.Join(c.CORS.AllowedOrigins, ","),

		// --- grpc ---
		"CYODA_GRPC_PORT":                         strconv.Itoa(c.GRPC.Port),
		"CYODA_GRPC_BIND_ADDRESS":                 c.GRPC.BindAddress,
		"CYODA_RETRY_FIXED_NUM_RETRIES":           strconv.Itoa(c.Callout.FixedNumRetries),
		"CYODA_CALLOUT_RESPONSE_TIMEOUT_MS":       renderMillis(c.Callout.ResponseTimeout),
		"CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS":   renderMillis(c.Callout.ResponseTimeoutMax),
		"CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES": strconv.Itoa(c.Callout.JoinedResponseMaxBytes),
		"CYODA_CALLOUT_JOINED_MAX_WAITERS":        strconv.Itoa(c.Callout.JoinedMaxWaiters),
		"CYODA_CALLOUT_HANDOVER_ALLOWANCE":        renderDuration(c.Callout.HandoverAllowance),
		"CYODA_CALLOUT_PASS_ALLOWANCE":            renderDuration(c.Callout.PassAllowance),
		"CYODA_CALLOUT_ENDPOINTS_FILE":            c.Callout.EndpointsFile,
		"CYODA_CALLOUT_READY_TIMEOUT_MS":          renderMillis(c.Callout.ReadyTimeout),

		// --- scheduler ---
		"CYODA_SCHEDULER_ENABLED":             strconv.FormatBool(c.Scheduler.Enabled),
		"CYODA_SCHEDULER_SCAN_INTERVAL":       renderDuration(c.Scheduler.ScanInterval),
		"CYODA_SCHEDULER_MAX_RUNS":            strconv.Itoa(c.Scheduler.MaxRuns),
		"CYODA_SCHEDULER_MAX_RUNS_PER_TENANT": strconv.Itoa(c.Scheduler.MaxRunsPerTenant),
		"CYODA_SCHEDULER_HEARTBEAT_INTERVAL":  renderDuration(c.Scheduler.HeartbeatInterval),
		"CYODA_SCHEDULER_STALE_AFTER":         renderDuration(c.Scheduler.StaleAfter),
		"CYODA_SCHEDULER_MAX_LOST_OWNERS":     strconv.Itoa(c.Scheduler.MaxLostOwners),
		"CYODA_SCHEDULER_RETRY_DELAY":         renderDuration(c.Scheduler.RetryDelay),
		"CYODA_SCHEDULER_RETRY_DELAY_MAX":     renderDuration(c.Scheduler.RetryDelayMax),
		"CYODA_SCHEDULER_SHUTDOWN_DRAIN":      renderDuration(c.Scheduler.ShutdownDrain),
	}
}

// TestRootConfigVars_MatchDefaults binds help.RootConfigVars()'s Default
// strings to what app.DefaultConfig() actually produces under an empty
// environment. A future change to a default in config.go that isn't mirrored
// in the table fails this test.
func TestRootConfigVars_MatchDefaults(t *testing.T) {
	for _, v := range help.RootConfigVars() {
		t.Setenv(v.Name, "")
		os.Unsetenv(v.Name)
	}

	cfg := app.DefaultConfig()
	got := defaultFor(cfg)
	for _, v := range help.RootConfigVars() {
		// The sidecar's settings are read by another command and bound to their
		// defaults in package main.
		if preConfigVars[v.Name] || v.Topic == "sidecar" {
			continue
		}
		want, ok := got[v.Name]
		if !ok {
			t.Errorf("%s: no defaultFor mapping — add one", v.Name)
			continue
		}
		if v.Default != want {
			t.Errorf("%s: table default %q != DefaultConfig() %q", v.Name, v.Default, want)
		}
	}
}
