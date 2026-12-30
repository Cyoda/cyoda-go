# cyoda Helm chart

Production-ready Helm deployment of cyoda-go backed by an external
Postgres, fronted by Gateway API (default) or a still-maintained
Ingress controller (transitional).

See `Chart.yaml` for the chart `version:`. `appVersion:` is pinned to the
binary release by `bump-chart-appversion.yml`.

## Installation

### Prerequisites

- Helm v4.1+ recommended (chart is `apiVersion: v2` and also installs
  cleanly from Helm v3.16+).
- Kubernetes 1.31+ (Gateway API CRDs required if using `gateway.enabled=true`).
- An existing Postgres instance reachable from the cluster, with a
  dedicated database and role for cyoda.
- The PostgreSQL extension `btree_gist`, unless you set
  `postgres.entityPeriods=false`. The migration Job installs it when its role
  has `CREATE` on the database; otherwise have an administrator run
  `CREATE EXTENSION btree_gist` in the database first. See
  [Period table](#period-table).
- A JWT RSA signing key. Generate with:
  ```bash
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 \
    -out jwt-signing-key.pem
  ```

### Create the required Secrets

```bash
kubectl create namespace cyoda

# Secrets go through private files, not the kubectl command line, which
# other local users can see. printf is a shell builtin.
(umask 077; printf '%s' 'postgres://cyoda:REDACTED@pg.example.com:5432/cyoda?sslmode=require' > dsn)
kubectl -n cyoda create secret generic cyoda-dsn --from-file=dsn=dsn
rm dsn

kubectl -n cyoda create secret generic cyoda-jwt \
  --from-file=signing-key.pem=./jwt-signing-key.pem
```

### Install

```bash
helm repo add cyoda https://cyoda.github.io/cyoda-go
helm repo update

helm install cyoda cyoda/cyoda -n cyoda \
  --set postgres.existingSecret=cyoda-dsn \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=platform-gateway" \
  --set "gateway.parentRefs[0].namespace=gateway-system" \
  --set "gateway.http.hostnames[0]=cyoda.example.com" \
  --set "gateway.grpc.hostnames[0]=grpc.cyoda.example.com"
```

### First admin token

The pod holds the signing key, so it can mint the first admin token:

```bash
kubectl exec -n cyoda cyoda-0 -- /cyoda token --tenant TENANT
```

Use it to create M2M clients: `POST /api/clients`.

### Separate migration DSN (optional, two-role DB model)

By default the migration Job and the runtime pods share one DSN
(`postgres.existingSecret`). For least-privilege deployments you can run the
migration Job (which performs DDL) as a dedicated **owner** role while the
runtime StatefulSet connects as a non-owner **runtime** role. Set
`migrate.postgres.existingSecret` (and optionally `existingSecretKey`, default
`dsn`) to a Secret holding the owner DSN:

```bash
(umask 077; printf '%s' 'postgres://cyoda_owner:REDACTED@pg.example.com:5432/cyoda?sslmode=require' > dsn-migrate)
kubectl -n cyoda create secret generic cyoda-dsn-migrate --from-file=dsn=dsn-migrate
rm dsn-migrate

helm upgrade cyoda cyoda/cyoda -n cyoda \
  --set migrate.postgres.existingSecret=cyoda-dsn-migrate
```

(combine the `--set migrate.postgres.existingSecret=…` flag with the flags
from your original `helm install` above.)

The runtime role must have the attribute `BYPASSRLS`: the tables carry
row-level security policies that only their owner bypasses otherwise, and reads
under them find nothing. Grant it `USAGE` on the schema and its sequences,
`SELECT, UPDATE` on the sequence `cyoda_stamp_floor`, `SELECT` on
`schema_migrations`, `SELECT, INSERT` on `entity_periods` (if the period table
is installed), and `SELECT, INSERT, UPDATE, DELETE` on the other tables.

The pods start right after the migration Job, which can create tables and
sequences. So before an install or upgrade, let the owner role grant these
privileges on its future objects too, with `ALTER DEFAULT PRIVILEGES IN SCHEMA
… GRANT … ON TABLES` and `… ON SEQUENCES` to the runtime role.

When `migrate.postgres.existingSecret` is unset, the migration Job falls back
to `postgres.existingSecret`, so existing single-DSN installs are unchanged.

### Period table

`postgres.entityPeriods` (default `true`) installs the database with a table
that makes counts and statistics at an old point in time fast. Each commit
writes one more row for every entity version it replaces. The value is fixed
when the database schema is created, or upgraded from v0.9.x. If you change it
later, the migration Job fails, and a pod that restarts does not start either,
until you set it back and run `helm upgrade` again. See
`cyoda help config database`.

### Upgrade from v0.9.x

Stop every pod, then back up the database, before `helm upgrade`. See
`cyoda help helm` (INSTALL / UPGRADE / UNINSTALL) for the Helm 4 and
autoscaling cases.

```bash
kubectl scale statefulset cyoda -n cyoda --replicas=0
kubectl wait statefulset/cyoda -n cyoda --for=jsonpath='{.status.replicas}'=0 --timeout=400s
# back up the database here
helm repo update
# add --set postgres.entityPeriods=false to install without the period table
helm upgrade cyoda cyoda/cyoda -n cyoda --reset-then-reuse-values
```

Repeat every `--set` when you retry a failed upgrade: Helm does not reuse its
values.

### NetworkPolicy (default ON)

The chart ships with `networkPolicy.enabled=true`. This restricts port
9091 (`/livez`/`/readyz`/`/metrics`) ingress to namespaces the operator
declares in `networkPolicy.metricsFromNamespaces`, and restricts
gossip-port (7946) ingress to the chart's own pods. Defense in depth
alongside the bearer-gated `/metrics`: even if the scrape credential
leaks, scrape attempts from unauthorised namespaces don't reach the
pod at all.

Default `metricsFromNamespaces` points at a namespace labelled
`kubernetes.io/metadata.name: monitoring` — the
kube-prometheus-stack default. Override if your monitoring stack lives
elsewhere:

```yaml
networkPolicy:
  enabled: true
  metricsFromNamespaces:
    - matchLabels:
        kubernetes.io/metadata.name: prometheus-system
```

**If your CNI does not enforce NetworkPolicy** (kindnet, default EKS
without a secondary CNI, some on-prem setups) the rendered policy is a
no-op. Set `networkPolicy.enabled=false` explicitly in that case —
shipping with a rendered policy that doesn't actually restrict traffic
is a false-sense-of-security footgun. The bearer on `/metrics` is the
active guardrail there.

### Metrics scraping and `/metrics` authentication

The chart ships with `CYODA_METRICS_REQUIRE_AUTH=true` so the admin
listener's `/metrics` endpoint requires `Authorization: Bearer <token>`.
`/livez` and `/readyz` remain unauthenticated (kubelet probes can't
carry bearers). The chart auto-generates the bearer token as a
Kubernetes Secret on first install (or pass
`monitoring.metricsBearer.existingSecret` to manage it yourself).

When `monitoring.serviceMonitor.enabled=true`, the rendered
`ServiceMonitor` references the same Secret via `bearerTokenSecret` so
Prometheus Operator scrapes authenticate transparently with no
operator wiring. To hand-scrape for a smoke check:

```bash
kubectl -n cyoda port-forward svc/cyoda 9091:metrics &
BEARER=$(kubectl -n cyoda get secret cyoda-metrics-bearer \
  -o jsonpath='{.data.bearer}' | base64 -d)
curl -H @- http://localhost:9091/metrics <<<"Authorization: Bearer $BEARER" | head
```

Rotation: delete the Kubernetes Secret and `helm upgrade` — the chart's
`lookup`+GitOps-guard pattern will generate a fresh token. Or pre-manage
the Secret via `existingSecret` and rotate it on your own schedule;
both the pod (via `_FILE`) and Prometheus (via `bearerTokenSecret`)
re-read automatically within one scrape interval.

### Scale to 3 replicas (cluster mode)

```bash
helm upgrade cyoda cyoda/cyoda -n cyoda \
  --reset-then-reuse-values \
  --set replicas=3
```

No mode flip needed — cluster mode is always on; at replicas=1 it runs
as a "cluster of one".

### Shutdown grace period

The chart sets `terminationGracePeriodSeconds: 390`. On `SIGTERM` a node first
drains its scheduled runs, and a run with a processor in flight that is not
declared `idempotent` is allowed to finish. The worst case from `SIGTERM` to
exit is

```
max(CYODA_SCHEDULER_SHUTDOWN_DRAIN + 10s, callout deadline) + 100s
callout deadline = (1 + CYODA_RETRY_FIXED_NUM_RETRIES) × CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS
                   + CYODA_DISPATCH_WAIT_TIMEOUT + CYODA_CALLOUT_HANDOVER_ALLOWANCE
```

— 375 s at the binary's defaults. With callout endpoints (below) the callout
deadline also has `CYODA_CALLOUT_READY_TIMEOUT_MS` and the pauses between
tries, 396.75 s in all, and with `CYODA_HTTP_SERVE_GRPC=true` the worst case is
2 s longer: set `terminationGracePeriodSeconds=400` when you list endpoints. If
you raise `CYODA_SCHEDULER_SHUTDOWN_DRAIN`
or any of those callout settings through `extraEnv`, raise
`terminationGracePeriodSeconds` to match. A pod killed before it has recorded
its runs' outcomes leaves its tasks to another node, which takes them over
after `CYODA_SCHEDULER_STALE_AFTER` (default `2m`). See `cyoda help run`
(SHUTDOWN TIMING).

### Extra volumes: the list of callout endpoints

`extraVolumes` adds volumes to the cyoda pods and `extraVolumeMounts` mounts
them in the cyoda container. Both are empty by default, and take Kubernetes
volume and volume-mount entries as they are. The volume names `secrets` and
`tmp` and the paths `/etc/cyoda/secrets` and `/tmp` are taken by the chart. The
migration Job does not get the volumes.

The usual use is the file that lists the compute nodes cyoda calls
(`cyoda help callout-endpoints`):

```bash
kubectl create configmap callout-endpoints -n cyoda --from-file=endpoints.yaml
```

```yaml
extraVolumes:
  - name: callout-endpoints
    configMap:
      name: callout-endpoints
extraVolumeMounts:
  - name: callout-endpoints
    mountPath: /etc/cyoda/callouts
    readOnly: true
extraEnv:
  - name: CYODA_CALLOUT_ENDPOINTS_FILE
    value: /etc/cyoda/callouts/endpoints.yaml
terminationGracePeriodSeconds: 400
```

cyoda reads the file at startup only. After a change of the ConfigMap, run
`kubectl rollout restart statefulset/cyoda -n cyoda`.

## Using with GitOps (Argo CD)

The chart auto-generates the HMAC Secret via Helm's `lookup` function
on first install. **This does not work with Argo CD's default render
path** (which uses `helm template`, where `lookup` is a no-op). Without
mitigation, Argo CD would re-randomize the HMAC secret on every
reconcile, breaking gossip encryption and inter-node HTTP dispatch auth.

The chart catches this at render time and fails with an actionable
error message. To fix:

**Option A: pre-create the Secrets and pass `existingSecret`.**
Do this for every chart-managed Secret you want to keep stable across
GitOps reconciles — HMAC and the metrics bearer.

```bash
(umask 077; openssl rand -hex 32 | tr -d '\n' > hmac-secret
  openssl rand -base64 36 | tr -d '\n' > metrics-bearer)
kubectl -n cyoda create secret generic cyoda-hmac --from-file=secret=hmac-secret
kubectl -n cyoda create secret generic cyoda-metrics-bearer --from-file=bearer=metrics-bearer
rm hmac-secret metrics-bearer
```

```yaml
cluster:
  hmacSecret:
    existingSecret: cyoda-hmac
monitoring:
  metricsBearer:
    existingSecret: cyoda-metrics-bearer
```

**Option B: use external-secrets-operator** to sync from a real secret
store (Vault, AWS Secrets Manager, etc.) into the Secret names.

## Reference topology (Gateway API + Cloudflare tunnel)

```
     ┌─────────────────────────┐
     │ External origin         │
     │ (Cloudflare tunnel etc) │
     └──────────┬──────────────┘
                │
     ┌──────────▼──────────────┐
     │ Gateway (platform ns)   │
     │ envoy-gateway, contour, │
     │ cilium, istio…          │
     └──┬────────────────────┬─┘
        │ HTTPRoute          │ GRPCRoute
        │                    │
    ┌───▼───┐            ┌───▼───┐
    │Service│            │Service│
    │cyoda: │            │cyoda: │
    │ http  │            │ grpc  │
    └───┬───┘            └───┬───┘
        │                    │
        └─────────┬──────────┘
                  │
             ┌────▼────┐
             │  cyoda  │
             │ pod(s)  │
             └─────────┘
```

## Migrating from ingress-nginx

`ingress-nginx` was retired by SIG Network in March 2026. The chart
ships `ingress.enabled=true` as a transitional affordance and
`gateway.enabled=true` (default) for Gateway API. For step-by-step
migration using [Ingress2Gateway 1.0][i2g], see
[`docs/migrating-from-ingress.md`](./docs/migrating-from-ingress.md).

[i2g]: https://kubernetes.io/blog/2026/03/20/ingress2gateway-1-0-release/

## Gateway API policy attachments (rate limiting, auth, WAF)

Gateway API 1.2 exposes per-controller policy attachments rather than
cross-controller annotations. The chart renders only `HTTPRoute` and
`GRPCRoute` — policy objects are deliberately operator-owned because
their shape and semantics differ by implementation. For concrete
`BackendTrafficPolicy` (rate limiting, retries) and `SecurityPolicy`
(JWT, CORS, IP allow-list) examples per controller (Envoy Gateway,
Cilium, Contour), see
[`docs/gateway-api-policies.md`](./docs/gateway-api-policies.md).

## Values reference

See [`values.yaml`](./values.yaml). Every key is documented inline.

## Troubleshooting

### "cluster.hmacSecret.existingSecret is required when the chart is rendered without live cluster access"

You're running `helm template`, `helm install --dry-run`, Argo CD
default path, or installing into a not-yet-created namespace. See
"Using with GitOps" above.

### `helm upgrade` hangs on the migration Job

Check logs: `kubectl logs -n cyoda job/cyoda-migrate-<release-revision>`.
If the migration is slow, increase `migrate.activeDeadlineSeconds`.
If the Job fails permanently, the upgrade stops before it changes the
StatefulSet — investigate before retrying. `cyoda help cli migrate` lists the
errors of a migration and what to do about each.

### `CYODA_*_FILE` in `extraEnv` causes install to fail with duplicate env

Remove it. The chart sets all four credential env vars (postgres DSN,
JWT signing key, HMAC, metrics bearer); to change a credential, change
the referenced `existingSecret`.
