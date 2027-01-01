---
topic: helm
title: "helm — Helm chart for Kubernetes deployment"
stability: stable
see_also:
  - run
  - cli.token
  - cli.migrate
  - config
  - config.database
  - config.auth
  - callout-endpoints
  - quickstart
---

# helm

## NAME

helm — the cyoda Helm chart (`cyoda/cyoda` from `https://cyoda.github.io/cyoda-go`; source `deploy/helm/cyoda`): values, Kubernetes objects, secrets provisioning, and install/upgrade commands.

## SYNOPSIS

```
helm repo add cyoda https://cyoda.github.io/cyoda-go
helm install cyoda cyoda/cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=prod-gateway"
```

## DESCRIPTION

The chart deploys cyoda-go on Kubernetes as a StatefulSet backed by an external PostgreSQL database (PostgreSQL 18; 17 is the oldest version that works). The chart requires Kubernetes `>=1.31.0`. It is published to the Helm repository `https://cyoda.github.io/cyoda-go` as `cyoda/cyoda`; its source is `deploy/helm/cyoda` (see CHART REPOSITORY).

Cyoda-go pods are stateless: all persistent state is in PostgreSQL. The chart renders a StatefulSet (not a Deployment) to give each pod a stable DNS identity for gossip peer discovery. Pod management policy is `Parallel` — pods start simultaneously rather than sequentially. Cluster mode is always enabled at the chart level; at `replicas=1` the binary runs as a cluster of one.

Credentials (Postgres DSN, JWT signing key, HMAC secret, metrics bearer token) are never stored in the ConfigMap. They are mounted via projected Secret volumes and read by the binary through `CYODA_*_FILE` env vars.

## CHART REPOSITORY

The chart is published to the Helm repository `https://cyoda.github.io/cyoda-go`:

```
helm repo add cyoda https://cyoda.github.io/cyoda-go
helm repo update
helm search repo cyoda/cyoda --versions
helm install cyoda cyoda/cyoda --version CHART_VERSION
```

A chart release normally carries the version of the cyoda release it runs. `helm search repo cyoda/cyoda --versions` lists each chart version with its app version, the cyoda image the chart runs unless `image.tag` is set. Without `--version`, Helm installs the newest chart.

To install from a checkout of the source tree, name the chart directory instead: `helm install cyoda ./deploy/helm/cyoda [--set ...]`. The examples below use the published chart, `cyoda/cyoda`.

## VALUES

Every key of the chart's `values.yaml`, with type, default, and purpose.

**`replicas`** — integer — default `1`
Number of cyoda pods. Scale up for multi-node cluster. At `replicas=1` the binary runs as a "cluster of one". When `autoscaling.enabled=true`, the HPA owns the replica count and the `replicas` value becomes the initial scale only.

**`logLevel`** — string — default `info`
Log level. Accepted values: `debug`, `info`, `warn`, `error`. Written to the ConfigMap as `CYODA_LOG_LEVEL`.

**`image.repository`** — string — default `ghcr.io/cyoda/cyoda`
Container image repository.

**`image.tag`** — string — default `""` (resolved to `.Chart.AppVersion`)
Image tag. When empty, the chart uses `.Chart.AppVersion`.

**`image.pullPolicy`** — string — default `IfNotPresent`
Image pull policy. Accepted values: `Always`, `IfNotPresent`, `Never`.

**`imagePullSecrets`** — list — default `[]`
List of `{name: <secretName>}` entries for private registries. Example: `[{name: ghcr-pull-secret}]`.

**`resources.requests.cpu`** — string — default `100m`
CPU request for cyoda containers.

**`resources.requests.memory`** — string — default `256Mi`
Memory request for cyoda containers.

**`resources.limits.cpu`** — string — default `1000m`
CPU limit for cyoda containers.

**`resources.limits.memory`** — string — default `512Mi`
Memory limit for cyoda containers.

**`postgres.existingSecret`** — string — default `""` — **REQUIRED**
Name of the Kubernetes Secret containing the Postgres DSN. The Secret must exist before install. The DSN value must be a full connection string: `postgres://user:pass@host:5432/db?sslmode=require`.

**`postgres.existingSecretKey`** — string — default `dsn`
Key within `postgres.existingSecret` whose value is the Postgres DSN.

**`postgres.entityPeriods`** — boolean — default `true`
Install the database with the period table, which makes counts and statistics at an old point in time fast and needs the PostgreSQL extension `btree_gist`. Written to the ConfigMap as `CYODA_POSTGRES_ENTITY_PERIODS`, which the migration Job and the pods both read. Fixed when the database schema is created, or upgraded from v0.9.x; if you change it later, the migration Job fails, and a pod that restarts does not start either, until you set it back and run `helm upgrade` again. See `config.database` for how to choose.

**`jwt.existingSecret`** — string — default `""` — **REQUIRED**
Name of the Kubernetes Secret containing the PEM-encoded RSA private key for JWT signing.

**`jwt.existingSecretKey`** — string — default `signing-key.pem`
Key within `jwt.existingSecret` whose value is the PEM-encoded RSA private key.

**`jwt.issuer`** — string — default `cyoda`
JWT issuer claim; must not be empty. Written to ConfigMap as `CYODA_JWT_ISSUER`.

**`jwt.expirySeconds`** — integer — default `300`
JWT token expiry in seconds, from 1 to 3600. Written to ConfigMap as `CYODA_JWT_EXPIRY_SECONDS`.

**`cluster.hmacSecret.existingSecret`** — string — default `""`
Name of an operator-managed Secret containing the HMAC secret. When empty, the chart auto-generates the Secret on first install using `lookup` to detect existing state. GitOps controllers (Argo CD) must set this to a pre-created Secret; the chart fails with an error if rendered without live cluster access (e.g. `helm template`, `--dry-run`) and no `existingSecret` is provided.

**`cluster.hmacSecret.existingSecretKey`** — string — default `secret`
Key within the HMAC Secret whose value is the hex-encoded HMAC secret. The binary reads it via `CYODA_HMAC_SECRET_FILE` and decodes hex to raw bytes.

**`extraEnv`** — list — default `[]`
Arbitrary additional env vars injected into the StatefulSet container. Each entry is `{name, value}` or `{name, valueFrom}`. Use for OTel configuration (`CYODA_OTEL_ENABLED`, `OTEL_EXPORTER_OTLP_ENDPOINT`, etc.), feature flags, and tuning knobs. Do not set `CYODA_*_FILE` credential vars or the four chart-managed credential env vars here — the chart sets those and Kubernetes rejects duplicates.

**`extraVolumes`** — list — default `[]`
Volumes added to the cyoda pods, each a Kubernetes volume with a `name`. The names `secrets` and `tmp` are taken by the chart. The migration Job does not get them. Use it for a file that a setting names, such as the list of callout endpoints; see EXAMPLES.

**`extraVolumeMounts`** — list — default `[]`
Mounts of these volumes in the cyoda container, each a Kubernetes volume mount with `name` and `mountPath`. The paths `/etc/cyoda/secrets` and `/tmp` are taken by the chart.

**`service.type`** — string — default `ClusterIP`
Kubernetes Service type for the main Service (ports 8080, 9090, 9091). Accepted values: `ClusterIP`, `NodePort`, `LoadBalancer`.

**`gateway.enabled`** — boolean — default `true`
Enable Gateway API routing. Renders `HTTPRoute` (port 8080) and `GRPCRoute` (port 9090). Mutually exclusive with `ingress.enabled`; both enabled triggers a `fail`. When `true`, `gateway.parentRefs` MUST be set to a non-empty list of operator-provided Gateway references; the chart's schema refuses an empty, null or missing list, and an entry with no `name`, so the install fails. On a cluster without a Gateway, set `gateway.enabled=false` (and use Ingress, or the `Service` directly).

**`gateway.parentRefs`** — list — default `[]` — **REQUIRED when `gateway.enabled=true`**
List of Gateway API parent references (operator-provided Gateway). The chart does not render the Gateway itself.

**`gateway.http.hostnames`** — list — default `[]`
HTTP hostnames for the `HTTPRoute`. When empty, the route matches all hostnames.

**`gateway.grpc.hostnames`** — list — default `[]`
gRPC hostnames for the `GRPCRoute`. When empty, the route matches all hostnames.

**`ingress.enabled`** — boolean — default `false`
Enable Ingress routing (transitional; `gateway.enabled=true` is preferred). Mutually exclusive with `gateway.enabled`.

**`ingress.className`** — string — default `""`
`ingressClassName` for the Ingress objects.

**`ingress.http.host`** — string — default `""`
Hostname for the HTTP Ingress rule.

**`ingress.http.paths`** — list — default `[{path: /, pathType: Prefix}]`
Path rules for the HTTP Ingress.

**`ingress.http.annotations`** — map — default `{}`
Annotations on the HTTP Ingress object.

**`ingress.http.tls`** — list — default `[]`
TLS configuration for the HTTP Ingress.

**`ingress.grpc.host`** — string — default `""`
Hostname for the gRPC Ingress rule.

**`ingress.grpc.paths`** — list — default `[{path: /, pathType: Prefix}]`
Path rules for the gRPC Ingress.

**`ingress.grpc.annotations`** — map — default `{nginx.ingress.kubernetes.io/backend-protocol: GRPC}`
Annotations on the gRPC Ingress object.

**`ingress.grpc.tls`** — list — default `[]`
TLS configuration for the gRPC Ingress.

**Rate-limit `/api/tenants/{tenant}/oauth/token` at the Gateway or Ingress.** The token endpoint authenticates callers that are not yet authenticated, with bcrypt. Each node bounds that work with `CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS` and answers `503` past the bound (it fails closed), so a flood of bad credentials can keep legitimate clients getting `503`. The chart does not render a rate limit. Configure a per-source rate limit for the `/api/tenants/{tenant}/oauth/token` path on the operator-provided Gateway (or with Ingress annotations, depending on the controller); the path matches `^/api/tenants/[^/]+/oauth/token$`. See `cyoda help auth tokens`.

**`monitoring.metricsBearer.existingSecret`** — string — default `""`
Name of an operator-managed Secret containing the static bearer token for `GET /metrics` authentication. When empty, the chart auto-generates the Secret. GitOps safety guard applies.

**`monitoring.metricsBearer.existingSecretKey`** — string — default `bearer`
Key within the metrics bearer Secret.

**`monitoring.serviceMonitor.enabled`** — boolean — default `false`
Render a `ServiceMonitor` (Prometheus Operator CRD). When enabled, Prometheus Operator scrapes `GET :9091/metrics` using the bearer token from `monitoring.metricsBearer` Secret.

**`monitoring.serviceMonitor.interval`** — string — default `30s`
Prometheus scrape interval.

**`monitoring.serviceMonitor.labels`** — map — default `{}`
Additional labels on the `ServiceMonitor` (used by Prometheus Operator's `serviceMonitorSelector`).

**`networkPolicy.enabled`** — boolean — default `true`
Render a `NetworkPolicy`. Restricts port 9091 (admin/metrics) ingress to namespaces declared in `metricsFromNamespaces`. Restricts port 7946 (gossip) ingress to chart-managed pods. Ports 8080 and 9090 are unrestricted at the NetworkPolicy layer (boundary is the Gateway/Ingress). Requires a CNI that enforces NetworkPolicy (Calico, Cilium, Weave). kindnet and some managed CNIs do not enforce NetworkPolicy — set `enabled=false` on those clusters.

**`networkPolicy.metricsFromNamespaces`** — list — default `[{matchLabels: {kubernetes.io/metadata.name: monitoring}}]`
Namespace selectors permitted to reach port 9091. Must be non-empty when `networkPolicy.enabled=true`.

**`autoscaling.enabled`** — boolean — default `false`
Render a `HorizontalPodAutoscaler` targeting the StatefulSet. When enabled, the HPA owns the replica count; the static `replicas` value becomes the initial count only.

**`autoscaling.minReplicas`** — integer — default `1`
HPA minimum replica count.

**`autoscaling.maxReplicas`** — integer — default `3`
HPA maximum replica count.

**`autoscaling.targetCPUUtilizationPercentage`** — integer — default `80`
HPA CPU utilization target. Omit or set to `0` to disable CPU-based scaling.

**`autoscaling.targetMemoryUtilizationPercentage`** — integer — not set by default
HPA memory utilization target. Uncomment in `values.yaml` to enable memory-based scaling.

**`autoscaling.behavior`** — map — default `{}`
HPA `behavior` block for stabilization windows and scale-up/scale-down policies (`autoscaling/v2` schema).

**`migrate.postgres.existingSecret`** — string — default `""`
Name of a Kubernetes Secret with a separate Postgres DSN for the migration Job: in a two-role database, the role that owns the schema and may run DDL, while `postgres.existingSecret` holds the runtime role, which needs the attribute `BYPASSRLS` because it does not own the tables. When empty, the migration Job uses `postgres.existingSecret` and `postgres.existingSecretKey`.

**`migrate.postgres.existingSecretKey`** — string — default `dsn`
Key within `migrate.postgres.existingSecret` whose value is the migration DSN. Used only when `migrate.postgres.existingSecret` is set.

**`migrate.activeDeadlineSeconds`** — integer — default `600`
`activeDeadlineSeconds` for the pre-upgrade migration Job. Kubernetes kills the Job when it is over, in the middle of a migration if need be. Before an upgrade that converts large tables, set it above the time the conversion takes on a copy of the database. `cyoda migrate` in the Job also stops after 5 minutes, but only between two migrations, and the next try goes on from there (`migrate.backoffLimit`).

**`migrate.backoffLimit`** — integer — default `2`
`backoffLimit` for the migration Job.

**`migrate.resources.requests.cpu`** — string — default `100m`
CPU request for the migration Job container.

**`migrate.resources.requests.memory`** — string — default `128Mi`
Memory request for the migration Job container.

**`migrate.resources.limits.cpu`** — string — default `500m`
CPU limit for the migration Job container.

**`migrate.resources.limits.memory`** — string — default `256Mi`
Memory limit for the migration Job container.

**`podDisruptionBudget.enabled`** — boolean — default `true`
Render a `PodDisruptionBudget`. Rendered only when `replicas > 1` or `autoscaling.enabled=true` with `maxReplicas > 1`.

**`podDisruptionBudget.minAvailable`** — integer — default `1`
Minimum available pods during voluntary disruptions.

**`serviceAccount.create`** — boolean — default `true`
Create a dedicated `ServiceAccount`. The ServiceAccount is a Helm pre-install/pre-upgrade hook with weight `-10` so it exists before the migration Job (weight `0`).

**`serviceAccount.name`** — string — default `""` (resolved to the chart fullname)
Name of the ServiceAccount. When empty, the chart fullname is used.

**`serviceAccount.annotations`** — map — default `{}`
Annotations on the ServiceAccount (e.g. for IRSA/Workload Identity).

**`podAnnotations`** — map — default `{}`
Annotations added to all pods in the StatefulSet.

**`podLabels`** — map — default `{}`
Labels added to all pods in the StatefulSet.

**`nodeSelector`** — map — default `{}`
Node selector for the StatefulSet pod spec.

**`tolerations`** — list — default `[]`
Tolerations for the StatefulSet pod spec.

**`affinity`** — map — default `{}`
Affinity rules for the StatefulSet pod spec.

**`terminationGracePeriodSeconds`** — integer — default `400`
Seconds Kubernetes waits after `SIGTERM` before it kills a pod. It must cover the node's worst-case shutdown, `max(CYODA_SCHEDULER_SHUTDOWN_DRAIN + 10, callout deadline) + 100` seconds, which is 375 s at the binary's defaults, 396.75 s with a list of callout endpoints (`CYODA_CALLOUT_ENDPOINTS_FILE`), and 2 s more with `CYODA_HTTP_SERVE_GRPC=true`. The default covers all of these. Raise it when you raise `CYODA_SCHEDULER_SHUTDOWN_DRAIN`, `CYODA_RETRY_FIXED_NUM_RETRIES`, `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`, `CYODA_DISPATCH_WAIT_TIMEOUT`, `CYODA_CALLOUT_HANDOVER_ALLOWANCE` or `CYODA_CALLOUT_READY_TIMEOUT_MS`. Must be `>= 1`. See `cyoda help run` (SHUTDOWN TIMING).

**`nameOverride`** — string — default `""`
Override the chart name component of generated resource names.

**`fullnameOverride`** — string — default `""`
Override the full generated resource name prefix.

## CRDS / OBJECTS

The chart renders the following Kubernetes objects. Conditional objects note their enabling value.

**Always rendered:**

- `StatefulSet` (`apps/v1`) — the cyoda workload. `podManagementPolicy: Parallel`. `updateStrategy: RollingUpdate`. `terminationGracePeriodSeconds` from values (default `400`). No `volumeClaimTemplates` (cyoda is stateless vs. PostgreSQL). Mounts a projected Secret volume at `/etc/cyoda/secrets` (mode `0400`), an `emptyDir` at `/tmp`, and the `extraVolumeMounts`. Runs as UID/GID 65532, non-root, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, all capabilities dropped, `seccompProfile: RuntimeDefault`.
- `Service` (`v1`) — ClusterIP Service exposing ports `8080` (http), `9090` (grpc), `9091` (metrics).
- `Service` (headless, `v1`) — `clusterIP: None`, `publishNotReadyAddresses: true`. Exposes port `7946` TCP and UDP for gossip (memberlist). Used as the `serviceName` for the StatefulSet.
- `ConfigMap` (`v1`) — non-sensitive env vars loaded via `envFrom`. Contains: `CYODA_HTTP_PORT`, `CYODA_GRPC_PORT`, `CYODA_ADMIN_PORT`, `CYODA_HTTP_BIND_ADDRESS`, `CYODA_GRPC_BIND_ADDRESS`, `CYODA_ADMIN_BIND_ADDRESS`, `CYODA_METRICS_REQUIRE_AUTH`, `CYODA_IAM_MODE`, `CYODA_REQUIRE_JWT`, `CYODA_STORAGE_BACKEND`, `CYODA_POSTGRES_AUTO_MIGRATE`, `CYODA_POSTGRES_ENTITY_PERIODS`, `CYODA_CLUSTER_ENABLED`, `CYODA_SEED_NODES`, `CYODA_LOG_LEVEL`, `CYODA_JWT_ISSUER`, and `CYODA_JWT_EXPIRY_SECONDS`. Is a Helm pre-install/pre-upgrade hook with weight `-10`.
- `Job` (`batch/v1`) — migration Job running `cyoda migrate`. Helm pre-install/pre-upgrade hook (weight `0`, delete policy `before-hook-creation,hook-succeeded`). Mounts only the Postgres DSN Secret (principle of least privilege). Uses `restartPolicy: Never`.
- `NetworkPolicy` (`networking.k8s.io/v1`) — rendered when `networkPolicy.enabled=true`. (Conditional.)
- `Secret` (HMAC) — rendered when `cluster.hmacSecret.existingSecret=""`. Manages the hex-encoded HMAC secret. Auto-generates on first install; reuses on re-render via `lookup`. GitOps safety guard: fails if rendered without live cluster access. (Conditional.)
- `Secret` (metrics bearer) — rendered when `monitoring.metricsBearer.existingSecret=""`. Manages the static bearer token for `/metrics`. Auto-generates (48-char alphanumeric). GitOps safety guard applies. (Conditional.)

**Conditional:**

- `ServiceAccount` (`v1`) — rendered when `serviceAccount.create=true`. Helm hook weight `-10`.
- `HorizontalPodAutoscaler` (`autoscaling/v2`) — rendered when `autoscaling.enabled=true`.
- `PodDisruptionBudget` (`policy/v1`) — rendered when `podDisruptionBudget.enabled=true` and `replicas > 1` or `autoscaling.maxReplicas > 1`.
- `HTTPRoute` (`gateway.networking.k8s.io/v1`) — rendered when `gateway.enabled=true`. Routes port 8080.
- `GRPCRoute` (`gateway.networking.k8s.io/v1`) — rendered when `gateway.enabled=true`. Routes port 9090.
- `Ingress` (HTTP, `networking.k8s.io/v1`) — rendered when `ingress.enabled=true`. Mutually exclusive with `gateway.enabled`.
- `Ingress` (gRPC, `networking.k8s.io/v1`) — rendered when `ingress.enabled=true`.
- `ServiceMonitor` (`monitoring.coreos.com/v1`) — rendered when `monitoring.serviceMonitor.enabled=true`. References the metrics bearer Secret for scrape authentication.

## GENERATING SECRETS

**JWT signing key** — generate an RSA-2048 private key and load it into a Kubernetes Secret:

```
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out signing.pem
kubectl create secret generic cyoda-jwt -n cyoda \
  --from-file=signing-key.pem=signing.pem
```

This key is also the root secret for issued signing key pairs; see `config.auth` before replacing it.

**HMAC secret** — generate 32 bytes of entropy (64 hex chars) and load into a Kubernetes Secret:

```
# The secret goes through a private file, not the kubectl command line,
# which other local users can see.
(umask 077; openssl rand -hex 32 | tr -d '\n' > hmac-secret)
kubectl create secret generic cyoda-hmac -n cyoda --from-file=secret=hmac-secret
rm hmac-secret
```

See `quickstart` for accepted key formats and format-specific `openssl` commands.

## SECRETS PROVISIONING

The chart never stores credentials in the ConfigMap. All credentials are mounted via a projected Secret volume at `/etc/cyoda/secrets` and read by the binary through `CYODA_*_FILE` env vars. The file paths and corresponding env vars are set in the StatefulSet env block:

- `CYODA_POSTGRES_URL_FILE=/etc/cyoda/secrets/postgres-dsn` — sourced from `postgres.existingSecret` key `postgres.existingSecretKey`.
- `CYODA_JWT_SIGNING_KEY_FILE=/etc/cyoda/secrets/jwt-signing-key.pem` — sourced from `jwt.existingSecret` key `jwt.existingSecretKey`.
- `CYODA_HMAC_SECRET_FILE=/etc/cyoda/secrets/hmac-secret` — sourced from the chart-managed or operator-provided HMAC Secret.
- `CYODA_METRICS_BEARER_FILE=/etc/cyoda/secrets/metrics-bearer` — sourced from the chart-managed or operator-provided metrics bearer Secret.

The projected volume `defaultMode` is `0400` (owner read-only). The pod `securityContext.fsGroup=65532` ensures mounted Secret files are readable by the non-root container user.

The migration Job mounts only the Postgres DSN Secret (principle of least privilege). It does not receive JWT, HMAC or metrics bearer credentials.

**GitOps safety guard (HMAC and metrics bearer secrets):** When `existingSecret` is empty, the chart uses `lookup` to detect whether the Secret already exists. On first install with live cluster access, it generates a random value. On subsequent renders, it reuses the existing value. When `lookup` returns no result (because Helm is run without live cluster access — `helm template`, `--dry-run`, Argo CD, first-time `--create-namespace`), the chart fails with an explicit error message. To avoid this: either pre-create the Secret and set `existingSecret`, use `external-secrets-operator`, or create the namespace first with `kubectl create namespace`.

**CYODA_METRICS_REQUIRE_AUTH:** The ConfigMap always sets `CYODA_METRICS_REQUIRE_AUTH=true` on Helm deployments. This forces the binary's coupled-predicate validator to refuse startup if the metrics bearer Secret is absent or empty, providing a belt-and-braces guard against chart misconfiguration.

## INSTALL / UPGRADE / UNINSTALL

**Install (pre-create secrets, then install):**

Create the namespace first: with `--create-namespace` the namespace does not exist yet when Helm renders, which trips the GitOps safety guard (see SECRETS PROVISIONING). Secrets go through private files, not kubectl's command line; `printf` is a shell builtin, so the DSN is on no process's command line either.

```
kubectl create namespace cyoda
(umask 077; printf '%s' 'postgres://cyoda:secret@pg-host:5432/cyoda?sslmode=require' > pg-dsn)
kubectl create secret generic cyoda-pg -n cyoda --from-file=dsn=pg-dsn
rm pg-dsn
kubectl create secret generic cyoda-jwt -n cyoda --from-file=signing-key.pem=signing.pem

helm install cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=prod-gateway" \
  --set "gateway.parentRefs[0].namespace=gateway-system"
```

**Pin the image by digest.** The chart runs `image.repository:image.tag`, and the tag defaults to the chart's app version. A tag can be moved, so for production check the signature of the release you run and give the chart its digest: set `image.tag` to `<version>@<digest>`, for example `--set image.tag="0.9.0@$D"`, where `$D` is the digest the check printed (`cyoda help install`, *Container image*).

The chart attaches its routes to an existing Gateway (`gateway.parentRefs`, required while `gateway.enabled` is `true`, the default). On a cluster without one, replace the two `gateway.parentRefs` lines with `--set gateway.enabled=false`; see *Bare-cluster install* under EXAMPLES.

**Upgrade:**

```
helm repo update
helm upgrade cyoda cyoda/cyoda \
  --namespace cyoda \
  --reset-then-reuse-values
```

Without `--version`, Helm upgrades to the newest chart; add `--version <chart version>` to pin one. `--reset-then-reuse-values` keeps the values you set and takes the new chart's defaults for the rest. `--reuse-values` does not: it reuses the old release's whole value set, so a value that a newer chart adds would be missing. Add `--set` for any value you change.

**Upgrade from v0.9.x or earlier:** every pod must be stopped before `helm upgrade`, because the migration Job changes the database for all of them and a pod of the earlier version must not write to it afterwards. Decide `postgres.entityPeriods` before you upgrade. Scale to zero, wait until the pods are gone, back up the database, and upgrade. The backup is the only way back: the earlier version cannot start on an upgraded database.

```
kubectl scale statefulset cyoda -n cyoda --replicas=0
kubectl wait statefulset/cyoda -n cyoda --for=jsonpath='{.status.replicas}'=0 --timeout=400s
# back up the database here
helm repo update
# add --set postgres.entityPeriods=false to install without the period table
helm upgrade cyoda cyoda/cyoda \
  --namespace cyoda \
  --reset-then-reuse-values
```

`helm upgrade` starts the number of pods in `replicas` again. Two cases need one more step:

- With `autoscaling.enabled=true` the chart sets no replica count and the autoscaler does not act on zero replicas. Scale up after the upgrade: `kubectl scale statefulset cyoda -n cyoda --replicas=<minReplicas>`.
- A release installed with Helm 4 uses server-side apply, where `kubectl scale` takes over the replica count. If `helm upgrade` reports a conflict on `.spec.replicas`, run it again with `--force-conflicts`.

If the migration Job fails, the StatefulSet stays at zero. Read the log of the Job's first pod before you run `helm upgrade` again, which deletes the Job; `cyoda help cli migrate` explains each error. Repeat every `--set` on the retry: Helm does not reuse the values of a failed upgrade. If you restore the backup instead, scale the StatefulSet up again: it still runs the earlier version.

**Uninstall:**

```
helm uninstall cyoda --namespace cyoda
```

Uninstall deletes the release's objects, including the HMAC and metrics bearer Secrets the chart generated. It does not delete the ConfigMap `cyoda-env` and the ServiceAccount, which the chart creates as install hooks (delete them with `kubectl delete configmap,serviceaccount -n cyoda -l app.kubernetes.io/instance=cyoda`), the Secrets you created (`cyoda-pg`, `cyoda-jwt`, and any you named in an `existingSecret`), the namespace, or the database.

**Dry-run (template rendering without cluster access):** without cluster access the chart cannot generate the HMAC and metrics bearer Secrets, so it needs their names. `helm template` reads no Secret; create them before you apply the rendered manifests. The HMAC secret is 32 random bytes written as 64 hex characters (see GENERATING SECRETS); the pods do not start with a shorter one.

```
(umask 077; openssl rand -hex 32 | tr -d '\n' > hmac-secret; openssl rand -hex 32 | tr -d '\n' > metrics-bearer)
kubectl create secret generic cyoda-hmac -n cyoda --from-file=secret=hmac-secret
kubectl create secret generic cyoda-metrics-bearer -n cyoda --from-file=bearer=metrics-bearer
rm hmac-secret metrics-bearer
helm template cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set cluster.hmacSecret.existingSecret=cyoda-hmac \
  --set monitoring.metricsBearer.existingSecret=cyoda-metrics-bearer \
  --set "gateway.parentRefs[0].name=prod-gateway"
```

## EXAMPLES

**Bare-cluster install** — `gateway.enabled=false` disables the Gateway API route objects. Use this form on clusters without Gateway API CRDs (kind, minikube, most vanilla clusters). The chart falls back to the built-in `Service` for traffic ingress.

```
kubectl create namespace cyoda
(umask 077; printf '%s' 'postgres://cyoda:pass@db.example.com:5432/cyoda?sslmode=require' > pg-dsn)
kubectl create secret generic cyoda-pg -n cyoda --from-file=dsn=pg-dsn
rm pg-dsn
kubectl create secret generic cyoda-jwt -n cyoda --from-file=signing-key.pem=signing.pem

helm install cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set gateway.enabled=false
```

**Multi-replica cluster with HPA:**

```
helm install cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=prod-gateway" \
  --set "gateway.parentRefs[0].namespace=gateway-system" \
  --set replicas=3 \
  --set autoscaling.enabled=true \
  --set autoscaling.minReplicas=3 \
  --set autoscaling.maxReplicas=10
```

**With OTel tracing (via extraEnv):**

```
helm install cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=prod-gateway" \
  --set "gateway.parentRefs[0].namespace=gateway-system" \
  --set "extraEnv[0].name=CYODA_OTEL_ENABLED" \
  --set-string "extraEnv[0].value=true" \
  --set "extraEnv[1].name=OTEL_EXPORTER_OTLP_ENDPOINT" \
  --set "extraEnv[1].value=http://otel-collector.monitoring.svc.cluster.local:4318" \
  --set "extraEnv[2].name=OTEL_SERVICE_NAME" \
  --set "extraEnv[2].value=cyoda"
```

An environment value must be a string. `--set` reads `true`, `false` and numbers as YAML scalars of those types, which the chart's schema refuses for `extraEnv[].value`; pass such values with `--set-string`, or quote them in a values file (`value: "true"`).

**With compute nodes that cyoda calls (a list of callout endpoints):**

```
kubectl create configmap callout-endpoints --namespace cyoda \
  --from-file=endpoints.yaml

helm upgrade cyoda cyoda/cyoda --namespace cyoda --reset-then-reuse-values \
  --set-json 'extraVolumes=[{"name":"callout-endpoints","configMap":{"name":"callout-endpoints"}}]' \
  --set-json 'extraVolumeMounts=[{"name":"callout-endpoints","mountPath":"/etc/cyoda/callouts","readOnly":true}]' \
  --set-json 'extraEnv=[{"name":"CYODA_CALLOUT_ENDPOINTS_FILE","value":"/etc/cyoda/callouts/endpoints.yaml"}]'
```

Each of these lists replaces the release's whole list: name every entry you keep. cyoda reads the file at startup only. After a change of the ConfigMap, restart the pods: `kubectl rollout restart statefulset/cyoda --namespace cyoda`. For the file's format see `cyoda help callout-endpoints`.

**With trusted-key registration and admin clients enabled (via extraEnv):**

The chart has no dedicated values for the IAM feature flags. Every replica gets the same value, and changing it rolls the pods, which the flags need because each node reads them at startup (see `cyoda help auth integration`).

```
helm upgrade cyoda cyoda/cyoda \
  --namespace cyoda --reset-then-reuse-values \
  --set "extraEnv[0].name=CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED" \
  --set-string "extraEnv[0].value=true" \
  --set "extraEnv[1].name=CYODA_IAM_M2M_ADMIN_ROLE_ENABLED" \
  --set-string "extraEnv[1].value=true"
```

Helm does not merge lists: the `extraEnv` list given with `--set` replaces the release's whole `extraEnv` list. List every entry you keep.

**With ServiceMonitor for Prometheus Operator:**

```
helm install cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=prod-gateway" \
  --set "gateway.parentRefs[0].namespace=gateway-system" \
  --set monitoring.serviceMonitor.enabled=true \
  --set monitoring.serviceMonitor.labels.release=prometheus
```

**First admin token:**

The pods hold the signing key, so `cyoda token` in a pod signs the first admin token; the image's binary is `/cyoda`:

```
TOKEN=$(kubectl exec -n cyoda cyoda-0 -- /cyoda token --tenant acme)
```

Use it to create the M2M clients that applications and compute nodes use (`POST /api/clients`). The chart's NOTES print the same command. See `cli.token`.

**With Gateway API (requires operator-provided Gateway):**

```
helm install cyoda cyoda/cyoda \
  --namespace cyoda \
  --set postgres.existingSecret=cyoda-pg \
  --set jwt.existingSecret=cyoda-jwt \
  --set "gateway.parentRefs[0].name=prod-gateway" \
  --set "gateway.parentRefs[0].namespace=gateway-system" \
  --set "gateway.http.hostnames[0]=api.example.com" \
  --set "gateway.grpc.hostnames[0]=grpc.example.com"
```

## SEE ALSO

- run
- cli.migrate
- config
- config.database
- config.auth
- callout-endpoints
- quickstart
