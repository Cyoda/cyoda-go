# Running cyoda on Google Cloud Run

This handbook takes you from an empty Google Cloud project to a running cyoda with one compute node, and shows how to operate both. You need no earlier experience with cyoda.

- [What you build](#what-you-build)
- [Decide: always on, or asleep when idle](#decide-always-on-or-asleep-when-idle)
- [Set up](#set-up)
- [Settings and sizes](#settings-and-sizes)
- [Who may call what](#who-may-call-what)
- [When instances stop](#when-instances-stop)
- [Upgrades and going back](#upgrades-and-going-back)
- [Long background work](#long-background-work)
- [Logs](#logs)
- [Troubleshooting](#troubleshooting)
- [Cost](#cost)
- [What was measured](#what-was-measured)
- [Remove everything](#remove-everything)

## What you build

Cyoda stores entities and moves them through workflows. A workflow step can call your own code. The program that holds this code is a **compute node**; the call is a **callout**. While it works, your code can send requests back to cyoda: **callbacks**. This handbook calls the cyoda server the **pnode**.

```
 client ──HTTPS──▶ Cloud Run service "cyoda" (the pnode) ──▶ Cloud SQL for PostgreSQL
                        │        ▲
               callout  │        │  callbacks, on the same connection
                        ▼        │
                   Cloud Run service "greeter" (the compute node)
                     ├─ container "sidecar": cyoda sidecar, takes the calls
                     └─ container "app": your application, plain HTTP
```

- Cyoda finds the compute node in a list that you write. It opens a connection for each callout, so the compute node can scale to zero.
- `cyoda sidecar` turns a callout into an HTTP `POST` to your application. The application needs no cyoda library and no gRPC.
- The database is Cloud SQL for PostgreSQL 18.

**One pnode instance only.** Run the pnode with a maximum of one instance. Several pnodes form a cluster and must reach each other directly, which instances of a Cloud Run service cannot do. To run several pnodes, use Kubernetes (`cyoda help helm`).

During a deployment, and sometimes for a short time at a traffic peak, two instances run side by side. They share entities and scheduled work through the database. But a change of a model or a signing key on one is not announced to the other, which can use its old copy of a model for up to 6 minutes, and of the signing keys for about one minute. So do not change models, workflows or signing keys during a deployment. That is also why two instances are no permanent setup.

## Decide: always on, or asleep when idle

| | Always on | Asleep when idle |
|---|---|---|
| Minimum instances of the pnode | 1 | 0 |
| First request after a pause | normal | waits until the pnode has started |
| Scheduled transitions | fire on time | fire only while the pnode is awake |
| Choose it for | workflows with schedules that must be on time; steady use | workflows without schedules; development, occasional use |

A pnode that is asleep does nothing at all. A scheduled transition that falls due waits until a request wakes the pnode. If the schedule has a time limit (`timeoutMs`) and the limit has passed by then, it never fires. A request can wake the pnode in time: let [Cloud Scheduler](https://cloud.google.com/scheduler/docs) call `$PNODE_URL/api/health` 5 minutes before a schedule is due, and every 5 minutes until the work is done. After the last request the pnode stays awake for at most 15 minutes. If schedules can fall due at any time, keep it always on.

**Billing setting of the pnode: always instance-based** (`--no-cpu-throttling`), in both columns. Cloud Run's other setting, request-based billing, gives an instance CPU only while it handles a request. The pnode also works between requests: it fires schedules, runs asynchronous searches, and reads from the database, every minute, which signing keys are valid. Without CPU for ten minutes it refuses every token with `401` until it has done so again. With instance-based billing and a minimum of 0, an instance still stops at most 15 minutes after its last request.

**Billing setting of the compute node: request-based**, the default. All its work happens within a request: the callout. While no callout is open it costs next to nothing. For work that goes on after the answer, read [Long background work](#long-background-work).

## Set up

Run the commands in [Cloud Shell](https://cloud.google.com/shell/docs), which has `gcloud`, Docker, `openssl`, `jq` and `curl` ready, or in `bash` on your own Linux computer with these programs. You need the role Owner in a project with billing enabled.

**If a step fails, correct the cause and run the step again.** All steps are made for that. On a second run a `create` command says that the thing exists already; ignore this and go on.

### 1. Set the variables

Change the first three values before you run the block:

- `PROJECT` is the id of your Google Cloud project.
- `REGION` is one of Google's [regions](https://cloud.google.com/run/docs/locations).
- `TENANT` is a name of your choice. Cyoda keeps the data of each tenant apart. Up to 100 letters, digits, `.`, `_` and `-`, the first a letter or digit; not `SYSTEM` or `PLATFORM`. It appears in addresses and logs.

```bash
mkdir -p ~/cyoda-run && cd ~/cyoda-run
cat > env.sh <<'END'
export PROJECT=your-project-id
export REGION=us-central1
export TENANT=acme
export CYODA_IMAGE=ghcr.io/cyoda/cyoda:0.10.0
export APP_TAG=1

export CLOUDSDK_CORE_PROJECT=$PROJECT CLOUDSDK_RUN_REGION=$REGION
export PROJECT_NUMBER=$(gcloud projects describe "$PROJECT" --format='value(projectNumber)')
export PNODE_URL=https://cyoda-$PROJECT_NUMBER.$REGION.run.app
export CNODE_URL=https://greeter-$PROJECT_NUMBER.$REGION.run.app
export PNODE_SA=cyoda-pnode@$PROJECT.iam.gserviceaccount.com
export CNODE_SA=cyoda-greeter@$PROJECT.iam.gserviceaccount.com
export DB_CONNECTION=$PROJECT:$REGION:cyoda-db
export APP_IMAGE=$REGION-docker.pkg.dev/$PROJECT/apps/greeter

# The cyoda program. "cyoda help TOPIC" shows its manual.
cyoda() { docker run --rm "$CYODA_IMAGE" "$@"; }

# Changes a value in this file.
set_env() { sed -i "s|^export $1=.*|export $1=$2|" ~/cyoda-run/env.sh && source ~/cyoda-run/env.sh; }

# Stores its input as the newest version of a secret.
store() {
  gcloud secrets describe "$1" </dev/null >/dev/null 2>&1 || gcloud secrets create "$1" </dev/null
  gcloud secrets versions add "$1" --data-file=-
}

# Prints a cyoda admin token, valid for five minutes. Used by api; do not run it alone.
cyoda_token() {
  CYODA_JWT_SIGNING_KEY=$(gcloud secrets versions access latest --secret=cyoda-signing-key) \
    docker run --rm -e CYODA_JWT_SIGNING_KEY "$CYODA_IMAGE" \
    token --tenant "$TENANT" --roles ROLE_ADMIN,ROLE_M2M
}

# curl as cyoda admin, with JSON.
api() {
  printf 'Authorization: Bearer %s\nContent-Type: application/json\n' "$(cyoda_token)" |
    curl --fail-with-body -sS -H @- "$@"
}

# Starts a new pnode, which reads all secrets again.
restart_pnode() { gcloud run services update cyoda --update-env-vars="RESTARTED=$(date +%s)"; }

# Creates an entity, which causes a callout, and shows the result.
check_callout() {
  local answer id
  answer=$(api -d '{"name":"Grace","greeting":""}' "$PNODE_URL/api/entity/JSON/visitor/1")
  id=$(jq -r '.[0].entityIds[0]' <<<"$answer" 2>/dev/null) || { echo "$answer"; return 1; }
  api "$PNODE_URL/api/entity/$id" | jq '{state: .meta.state, data}'
}
END
source env.sh
echo "$PNODE_URL"
```

The last line prints an address with a number after `cyoda-`. Cloud Run derives a service's address from its name, the project number and the region, so both addresses are known before the services exist.

**After each break, run `cd ~/cyoda-run && source env.sh` first.** A new shell has none of these variables and commands. Keep the files of `~/cyoda-run` in version control: every later release needs them, none holds a secret, and Google deletes the home directory of a Cloud Shell that nobody has used for 120 days.

Cloud Run takes the public cyoda image from `ghcr.io` directly. 0.10.0 is the first release with callout endpoints. For production, check the image's signature and use its digest: `cyoda help install`, *Container image*.

### 2. Enable the APIs

```bash
gcloud services enable run.googleapis.com sqladmin.googleapis.com \
  secretmanager.googleapis.com artifactregistry.googleapis.com iam.googleapis.com
```

### 3. Create the database

This takes several minutes.

```bash
gcloud sql instances create cyoda-db --database-version=POSTGRES_18 \
  --edition=enterprise --tier=db-g1-small --region="$REGION" \
  --storage-size=10 --database-flags=max_connections=100
gcloud sql instances describe cyoda-db --format='value(state)'
```

The last command must print `RUNNABLE`. If it prints `PENDING_CREATE`, repeat it until it does. Then:

```bash
gcloud sql databases create cyoda --instance=cyoda-db
```

- `db-g1-small` is a small shared machine without a service-level agreement from Google. For production, replace `--tier=db-g1-small` by `--cpu=1 --memory=3840MiB` or more, and add `--availability-type=regional` for a standby in a second zone.
- Use PostgreSQL 18. Version 17 works too, older ones do not.
- The instance has a public address, but no network may connect to it. Cloud Run uses Google's own encrypted connection, which checks the service account.
- Cloud SQL makes a backup every day and keeps the last seven.

### 4. Create the two identities

Each service runs as a service account of its own.

```bash
gcloud iam service-accounts create cyoda-pnode
gcloud iam service-accounts create cyoda-greeter
gcloud projects add-iam-policy-binding "$PROJECT" \
  --member="serviceAccount:$PNODE_SA" --role=roles/cloudsql.client --condition=None
```

If a command here or below says that a service account does not exist, wait a minute and run it again: a new account is not known everywhere at once.

### 5. Create the secrets

**The signing key.** The pnode signs its tokens with it. Whoever has it can do everything in cyoda. It goes straight into Secret Manager.

```bash
gcloud secrets versions access latest --secret=cyoda-signing-key >/dev/null 2>&1 ||
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 | store cyoda-signing-key
```

**The database user and the database address.** The block makes a new password at each run and keeps it only in the secret.

```bash
(
  umask 077
  trap 'rm -f db-user.yaml' EXIT
  PW=$(openssl rand -hex 24)
  printf -- '--password: "%s"\n' "$PW" > db-user.yaml
  { gcloud sql users create cyoda --instance=cyoda-db --flags-file=db-user.yaml ||
    gcloud sql users set-password cyoda --instance=cyoda-db --flags-file=db-user.yaml; } &&
    printf 'postgres://cyoda:%s@/cyoda?host=/cloudsql/%s' "$PW" "$DB_CONNECTION" | store cyoda-db-url
)
```

**The list of compute nodes.** It holds no secret, but Secret Manager is the simplest way to give a Cloud Run service a file. `login: google` tells the pnode to prove its Google identity to the compute node's service. `cyoda help callout-endpoints` explains each field.

```bash
cat > endpoints.yaml <<END
endpoints:
  - name: greeter
    tenant: $TENANT
    tags: [greeter]
    url: $CNODE_URL
    login: google
END
store cyoda-endpoints < endpoints.yaml
```

**Let the pnode read all three.**

```bash
for s in cyoda-signing-key cyoda-db-url cyoda-endpoints; do
  gcloud secrets add-iam-policy-binding "$s" \
    --member="serviceAccount:$PNODE_SA" --role=roles/secretmanager.secretAccessor
done
```

### 6. Deploy the pnode

For a pnode that sleeps when idle, write `--min-instances=0`.

```bash
gcloud run deploy cyoda --image="$CYODA_IMAGE" --service-account="$PNODE_SA" \
  --no-invoker-iam-check --port=8080 \
  --min-instances=1 --max-instances=1 --no-cpu-throttling \
  --cpu=1 --memory=1Gi --timeout=600 \
  --liveness-probe=httpGet.path=/api/health,httpGet.port=8080,periodSeconds=10,timeoutSeconds=5,failureThreshold=3 \
  --add-cloudsql-instances="$DB_CONNECTION" \
  --set-secrets="/secrets/key/signing.pem=cyoda-signing-key:latest,/secrets/db/url=cyoda-db-url:latest,/secrets/endpoints/endpoints.yaml=cyoda-endpoints:latest" \
  --set-env-vars="CYODA_HTTP_BIND_ADDRESS=0.0.0.0,CYODA_IAM_MODE=jwt,CYODA_REQUIRE_JWT=true,CYODA_JWT_SIGNING_KEY_FILE=/secrets/key/signing.pem,CYODA_STORAGE_BACKEND=postgres,CYODA_POSTGRES_URL_FILE=/secrets/db/url,CYODA_POSTGRES_MAX_CONNS=20,CYODA_CALLOUT_ENDPOINTS_FILE=/secrets/endpoints/endpoints.yaml,CYODA_SCHEDULER_SHUTDOWN_DRAIN=2s"
```

`--no-invoker-iam-check` opens the service to the internet, where cyoda checks the callers itself. If the command is refused because of an organization policy (`run.managed.requireInvokerIam`), ask your administrator for an exception. The liveness probe replaces a pnode that has reported an internal failure.

At its first start the pnode creates its tables. Check it:

```bash
curl -sS "$PNODE_URL/api/health"    # {"status":"UP"}
api "$PNODE_URL/api/account"        # shows your tenant and two roles
```

### 7. Create the compute node's client

A **client** is an account for a program: an id and a secret. The compute node makes its callbacks with it. Cyoda shows the secret once, so the block stores it without printing it. If the client exists already, the block gives it a new secret.

```bash
CLIENT=$(api -X POST "$PNODE_URL/api/clients?clientId=greeter-node") ||
  CLIENT=$(api -X PUT "$PNODE_URL/api/clients/greeter-node/secret")
if jq -e .client_secret <<<"$CLIENT" >/dev/null; then
  jq -j .client_secret <<<"$CLIENT" | store greeter-client-secret
else
  echo "no client secret: $CLIENT"
fi
unset CLIENT
gcloud secrets add-iam-policy-binding greeter-client-secret \
  --member="serviceAccount:$CNODE_SA" --role=roles/secretmanager.secretAccessor
```

If it prints `no client secret`, the text after it says why.

Your own programs that call cyoda get clients in the same way: `cyoda help auth clients`.

### 8. Build the application

This application has one processor, `greet`. It reads the entity from cyoda with a callback and adds a greeting. The parts around it are those of the example in `cyoda help callout-endpoints`, which also shows criteria and schedule functions.

```bash
cat > app.mjs <<'END'
import http from 'node:http';
import { randomUUID } from 'node:crypto';
import { setTimeout as sleep } from 'node:timers/promises';

const CYODA = process.env.CYODA ?? 'http://127.0.0.1:8091/api'; // the sidecar's callback port

// A callback in the transaction of the callout. A retryable error is sent again, up to four times.
async function callback(callout, method, path, body) {
  const headers = {};
  if (callout.token) headers['X-Tx-Token'] = callout.token;
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  for (let wait = 100; ; wait *= 2) {
    const res = await fetch(CYODA + path, { method, headers, body: JSON.stringify(body), signal: callout.signal });
    const answer = await res.json();
    if (res.ok) return answer;
    const retryable = answer.properties?.retryable === true;
    if (!retryable || wait > 800) throw Object.assign(new Error(answer.detail), { retryable });
    await sleep(wait, undefined, { signal: callout.signal });
  }
}

const processors = {
  async greet(callout) {
    const { data } = await callback(callout, 'GET', `/entity/${callout.request.entityId}`);
    return { payload: { type: 'JSON', data: { ...data, greeting: `Hello, ${data.name}` } } };
  },
};

async function serve(req, res) {
  if (req.method === 'GET') return res.end('ok'); // the health check
  const gone = new AbortController(); // cyoda has given the callout up
  res.on('close', () => gone.abort());
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const request = JSON.parse(Buffer.concat(chunks).toString('utf8'));
  const answer = { id: randomUUID(), requestId: request.requestId, entityId: request.entityId, success: true };
  try {
    const work = processors[request.processorName];
    if (!work) throw new Error('this compute node does not know the callout');
    // The token arrives as ce-cyodatxtoken and goes back as X-Tx-Token.
    Object.assign(answer, await work({ request, token: req.headers['ce-cyodatxtoken'], signal: gone.signal }));
  } catch (err) {
    answer.success = false;
    answer.error = { code: 'FAILED', message: err.message, retryable: err.retryable === true };
  }
  res.writeHead(200, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(answer));
}

http.createServer((req, res) => serve(req, res).catch(() => res.destroy()))
  .listen(Number(process.env.APP_PORT ?? 9000), '0.0.0.0');
// The sidecar may need the application for 10 more seconds, so it goes on serving.
process.on('SIGTERM', () => setTimeout(() => process.exit(0), 11_000));
END

cat > Dockerfile <<'END'
FROM node:22-alpine
COPY app.mjs /app.mjs
USER node
CMD ["node", "/app.mjs"]
END

gcloud artifacts repositories create apps --repository-format=docker --location="$REGION"
gcloud auth configure-docker "$REGION-docker.pkg.dev" --quiet
docker build --platform=linux/amd64 -t "$APP_IMAGE:$APP_TAG" . && docker push "$APP_IMAGE:$APP_TAG"
```

### 9. Deploy the compute node

The service has two containers, so it is described in a file. The script writes the file from your variables and deploys it. Each run starts new instances.

```bash
cat > deploy-greeter.sh <<'END'
source ~/cyoda-run/env.sh
cat > ~/cyoda-run/greeter.yaml <<YAML
apiVersion: serving.knative.dev/v1
kind: Service
metadata:
  name: greeter
spec:
  template:
    metadata:
      annotations:
        autoscaling.knative.dev/minScale: "0"
        autoscaling.knative.dev/maxScale: "4"
    spec:
      serviceAccountName: $CNODE_SA
      containerConcurrency: 10
      timeoutSeconds: 120
      containers:
        - name: sidecar
          image: $CYODA_IMAGE
          args: ["sidecar"]
          ports:
            - name: h2c
              containerPort: 8090
          env:
            - {name: CYODA_SIDECAR_BIND_ADDRESS, value: "0.0.0.0"}
            - {name: CYODA_SIDECAR_APP_URL, value: "http://127.0.0.1:9000/"}
            - {name: CYODA_SIDECAR_CYODA_URL, value: "$PNODE_URL/api"}
            - {name: CYODA_SIDECAR_AUDIENCE, value: "$CNODE_URL"}
            - {name: CYODA_SIDECAR_TENANT_ID, value: "$TENANT"}
            - {name: CYODA_SIDECAR_CLIENT_ID, value: "greeter-node"}
            - {name: CYODA_SIDECAR_CLIENT_SECRET_FILE, value: "/secrets/client/secret"}
            - {name: DEPLOYED, value: "$(date +%s)"}
          volumeMounts:
            - {name: client, mountPath: /secrets/client}
          resources:
            limits: {cpu: "1", memory: 512Mi}
        - name: app
          image: $APP_IMAGE:$APP_TAG
          startupProbe:
            tcpSocket: {port: 9000}
            periodSeconds: 1
            timeoutSeconds: 1
            failureThreshold: 60
          livenessProbe:
            httpGet: {path: /health, port: 9000}
            periodSeconds: 10
            timeoutSeconds: 5
            failureThreshold: 3
          resources:
            limits: {cpu: "1", memory: 512Mi}
      volumes:
        - name: client
          secret:
            secretName: greeter-client-secret
            items:
              - {key: latest, path: secret}
YAML
gcloud run services replace ~/cyoda-run/greeter.yaml
END
bash deploy-greeter.sh
```

What matters in this file:

- **Only one container has `ports`:** the sidecar. It gets all requests from outside; none reaches the application's port 9000. The name `h2c` makes Cloud Run speak HTTP/2 to it, which callouts need. The sidecar listens on `0.0.0.0`, or Cloud Run cannot reach it.
- **The application calls `127.0.0.1:8091`** for callbacks. The containers of an instance share this address. `localhost` can mean an IPv6 address, where the port is not open.
- **The application has probes of its own.** The sidecar's port is open before the application listens, so a check of that port says nothing about the application. The sidecar waits for the application once, at its start, and does not watch it afterwards.
- **No start order is set.** Both containers start at the same time, and the sidecar takes no callout before the application listens.

`cyoda help cli sidecar` lists the sidecar's settings.

**Let the pnode call it, and nobody else.**

```bash
gcloud run services add-iam-policy-binding greeter \
  --member="serviceAccount:$PNODE_SA" --role=roles/run.invoker
curl -s -o /dev/null -w '%{http_code}\n' "$CNODE_URL"    # 403: strangers are refused
```

### 10. Check the whole path

A **model** describes one kind of entity; cyoda derives it from a sample. The model here is `visitor`, version `1`. **Locking** it makes it ready for entities. The **workflow** calls `greet` for each new entity: `calculationNodesTags` names the tag from the list of compute nodes, `SYNC` lets the operation wait for the answer, and `idempotent` says that cyoda may repeat the call. `"version": "1.5"` is the version of the workflow format.

```bash
api -d '{"name":"Ada","greeting":"Hello"}' "$PNODE_URL/api/model/import/JSON/SAMPLE_DATA/visitor/1"
api -X PUT "$PNODE_URL/api/model/visitor/1/lock"

cat > workflow.json <<'END'
{"importMode": "MERGE", "workflows": [{
  "version": "1.5", "name": "visitor", "initialState": "NEW", "active": true,
  "states": {
    "NEW": {"transitions": [{
      "name": "greet", "next": "GREETED", "manual": false,
      "processors": [{"type": "externalized", "name": "greet", "executionMode": "SYNC",
        "config": {"calculationNodesTags": "greeter", "idempotent": true}}]}]},
    "GREETED": {"transitions": []}}}]}
END
api -d @workflow.json "$PNODE_URL/api/model/visitor/1/workflow/import"
```

The first command prints an id in quotes, the other two an answer with `"success":true`. On a second run the first two say `MODEL_ALREADY_LOCKED`, which is fine.

Now create an entity and read it:

```bash
check_callout
```

Expected:

```json
{
  "state": "GREETED",
  "data": {
    "name": "Grace",
    "greeting": "Hello, Grace"
  }
}
```

The callout, the callback and the database work. If an error comes instead, wait two minutes and run `check_callout` again: the permission of step 9 can need some minutes. After that, go to [Troubleshooting](#troubleshooting).

### Your own application

To replace the example:

1. Write the application by `cyoda help callout-endpoints`: callouts, answers, callbacks, repeated work.
2. Let it listen on port 9000 on all interfaces, and answer `GET /health` with `200`. For another port or path, change `CYODA_SIDECAR_APP_URL` and both probes in `deploy-greeter.sh`.
3. Let it go on serving for 10 seconds after SIGTERM.
4. Give the processors in your workflow the names that the application knows, and a tag from `endpoints.yaml`.
5. Set CPU, memory, `containerConcurrency` and `timeoutSeconds` for your work: [Settings and sizes](#settings-and-sizes).
6. Release it: [A new version of your application](#a-new-version-of-your-application).

## Settings and sizes

### Request timeouts

Cloud Run ends a request that takes longer than the service's timeout, at most 60 minutes, and answers `504`. The pnode may still complete the operation. So after a `504`, read the entity before you send a write again. Set both timeouts above the longest time that cyoda allows.

| Service | Must cover | At the defaults | Set here |
|---|---|---|---|
| Compute node | one try: the ready time + the longest answer limit | 20 s + 60 s = 80 s | 120 s |
| Pnode | all callouts that one request waits for, one after another | 176.75 s for one callout: 4 tries × 30 s, and 56.75 s of waiting; 296.75 s if a workflow sets the longest answer limit, 60 s | 600 s, enough for two |

For other settings:

- compute node: `CYODA_CALLOUT_READY_TIMEOUT_MS` + `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`, and some seconds more;
- one callout at the pnode: (`CYODA_RETRY_FIXED_NUM_RETRIES` (3) + 1) × answer limit (`CYODA_CALLOUT_RESPONSE_TIMEOUT_MS`, 30 s) + `CYODA_DISPATCH_WAIT_TIMEOUT` (5 s) + `CYODA_CALLOUT_HANDOVER_ALLOWANCE` (30 s) + ready time (20 s) + pauses between tries (1.75 s for four tries). Multiply by the callouts of the longest request.

These are limits for bad days. A normal callout takes as long as your code does. Your clients need a timeout at least as long as the pnode's. See `cyoda help config grpc`.

### Database connections

| Pool of one pnode | Setting | Here |
|---|---|---|
| main | `CYODA_POSTGRES_MAX_CONNS` (default 25) | 20 |
| scheduler, and one for its heartbeat | `CYODA_POSTGRES_SCHEDULER_CONNS` (default 10) | 10 + 1 |
| models | `CYODA_POSTGRES_MODEL_CONNS` (default 8) | 8 |
| **Sum** | | **39** |

During a deployment two pnodes run, so the database must allow twice the sum: 78. That is why `max_connections` is 100; `db-g1-small` allows only 50 by default. Cloud Run also limits one instance to 100 connections to Cloud SQL.

An operation in a transaction holds a connection of the main pool while it waits for a callout. The size of the main pool is therefore about the number of such operations that run at one time. If you raise it, raise `max_connections` too.

### Load

- **Pnode.** One instance takes at most 80 requests per CPU at one time, Cloud Run's default. Further requests wait, and then fail with `429`. For more load, raise `--cpu` and `--memory`, `--concurrency`, the main pool, and the database, in step. There is no second instance to help.
- **Compute node.** One instance takes `containerConcurrency` callouts at one time, and Cloud Run starts up to `maxScale` instances. Choose the first for your code and the second for your budget. Set `minScale: "1"` if the first callout after a pause must not wait for a start.
- **Slow start of the application.** A callout waits 20 s for the compute node to be ready, over all its tries. If your application needs longer, make it start faster, keep one instance, or raise `CYODA_CALLOUT_READY_TIMEOUT_MS` and both timeouts.

The settings of the compute node are in `deploy-greeter.sh`; run it after a change.

### gRPC clients of the pnode

The pnode here serves REST only. If programs call it by gRPC, turn on both settings together:

```bash
gcloud run services update cyoda --use-http2 --update-env-vars=CYODA_HTTP_SERVE_GRPC=true
```

`--use-http2` makes Cloud Run speak HTTP/2 to the container for every request, and without `CYODA_HTTP_SERVE_GRPC` the pnode does not understand it. REST clients that use HTTP/1.1 go on as before, because Cloud Run stands between. Callbacks in the transaction of a callout need neither setting, gRPC included: they come on the callout's own connection. A compute node that dials in by gRPC keeps a request open, so the pnode never sleeps, and it must connect again when the request timeout ends the stream.

### Another database

Any PostgreSQL 18 works if the pnode can reach it: put its address into the secret `cyoda-db-url` and leave out `--add-cloudsql-instances`. Neon is a PostgreSQL service that itself stops when idle, so it saves money only where the pnode sleeps; a pnode that is awake asks the database for work every second. Neon runs in another cloud than Google's, so every statement travels further. It has not been tested with this setup.

## Who may call what

| Door | Who checks | What it protects against |
|---|---|---|
| Pnode | cyoda: every request for data needs a token that cyoda signed. The health check, the manual, the API description, the public keys and the token endpoint are open. | strangers, and one tenant reading another's data. Google's own check is off (`--no-invoker-iam-check`), because your clients have cyoda tokens and no Google identity. |
| Compute node, first check | Google: only the pnode's service account may invoke the service | strangers never reach your containers, start no instances and cause no cost |
| Compute node, second check | the sidecar: each call must carry a token signed by your pnode, for this address and this tenant | another program that may invoke the service by mistake, and work of another tenant |
| Callback port | open only inside the instance | everyone outside. Whoever reaches it acts as the compute node. |

The pnode is on the public internet. Its token endpoint must answer callers that have no token yet, and nothing here limits how often one address may try. For production:

1. Put an [external Application Load Balancer](https://docs.cloud.google.com/load-balancing/docs/https/setting-up-https-serverless) in front of the service `cyoda`. You need a domain and a certificate.
2. Add a [Cloud Armor rate limit](https://docs.cloud.google.com/armor/docs/rate-limiting-overview) for the path `^/api/tenants/[^/]+/oauth/token$`.
3. Set `PNODE_URL` in `env.sh` to the load balancer's address, run `bash deploy-greeter.sh`, and give your clients this address.
4. Close the direct way: `gcloud run services update cyoda --ingress=internal-and-cloud-load-balancing`. After that the `run.app` address refuses requests from outside, those of Cloud Shell too.

## When instances stop

Cloud Run can stop an idle instance at any time, one that is kept as a minimum too. It sends SIGTERM and ends the instance 10 seconds later. This time cannot be changed. An instance that still handles requests normally gets time to finish them first.

**Pnode.** A complete shutdown can take longer than 10 s (`cyoda help run`, SHUTDOWN TIMING). On Cloud Run everything ends after 10 s. What this means:

- **Operations of clients** are requests, so Cloud Run lets them finish before it stops the instance. In the rare case that it does not, the client gets an error. The database undoes what was not committed.
- **Scheduled transitions** are not requests, and Cloud Run does not wait for them. `CYODA_SCHEDULER_SHUTDOWN_DRAIN=2s` makes the pnode give up such work after 2 s, so that it can hand it back within the 10 s, and the next pnode starts it at once. With the default of 20 s the time would run out first, and the next pnode would wait 2 minutes before it takes over.
- **Processors in scheduled transitions** should be safe to repeat and marked `"idempotent": true`. A run that was cut while another kind of processor was working ends as `FAILED` and is not repeated. `GET /api/scheduled-tasks` lists such runs.
- **Asynchronous searches** are not requests either. One that is cut off starts again on the next pnode after about 5 minutes. A pnode that may sleep can also stop during a long search that nobody asks about.
- **Callbacks during the stop.** A callback on the callout's own connection still works over REST. A new gRPC callback is refused.

**Compute node.** On SIGTERM the sidecar takes no new callout and gives the open ones up to 10 s. The application gets SIGTERM at the same moment. It must go on serving during that time, as the example does.

## Upgrades and going back

Do not change models, workflows or signing keys while a deployment runs: see [One pnode instance only](#what-you-build).

### A new version of your application

Take a new tag for each version. Callouts in progress finish on the old instances.

```bash
cd ~/cyoda-run && source env.sh && set_env APP_TAG 2 &&
  docker build --platform=linux/amd64 -t "$APP_IMAGE:$APP_TAG" . &&
  docker push "$APP_IMAGE:$APP_TAG" && bash deploy-greeter.sh
gcloud run services describe greeter --format='value(spec.template.spec.containers[].image)'
check_callout
```

The last but one command shows the images of the new instances, with your new tag. If a workflow uses a new processor, release the application first and import the workflow afterwards.

To go back, run `set_env APP_TAG 1 && bash deploy-greeter.sh`.

### A new setting of the pnode

`gcloud run services update cyoda …` starts a new instance, sends new requests to it, and stops the old one. Check it with `check_callout`. To go back, set the old value again.

### A new version of cyoda

Read the release notes first. A new version can change the database when it starts. No earlier version may run during that change, and none can start on the changed database. So you stop the pnode and make a backup first. Cyoda is not available meanwhile. The pnode and the sidecar always have the same version.

**Stop the pnode:**

```bash
cd ~/cyoda-run && source env.sh && gcloud run services update cyoda --scaling=0
curl -s "$PNODE_URL/api/health"
gcloud run services logs read cyoda --limit=5
```

The second command must show an error of Google and no longer `{"status":"UP"}`. Requests in progress still finish, so also wait until the log shows a new `shutdown complete`. Repeat the last command until it does. If the line has not come after 11 minutes, a little more than the request timeout, the pnode was asleep or was cut off, and you can go on too.

**Install the new version.** Write its number in the first line. If a command fails, those after it do not run; correct the cause and run the block again.

```bash
NEW=0.10.1
gcloud sql backups create --instance=cyoda-db --description="before $NEW" &&
  set_env CYODA_IMAGE "ghcr.io/cyoda/cyoda:$NEW" &&
  bash deploy-greeter.sh &&
  gcloud run services update cyoda --image="$CYODA_IMAGE" &&
  gcloud run services update cyoda --scaling=auto
```

**Check it:**

```bash
curl -s "$PNODE_URL/api/help" | jq -r .version    # the new number
check_callout
```

A pnode has 30 s to connect and change the database (`CYODA_STARTUP_TIMEOUT`). For a large database, raise it for this deployment if the release notes say that the change takes long; Cloud Run waits 4 minutes for the start. If the change is interrupted, the pnode refuses to start and its log says `dirty`: see `cyoda help cli migrate`.

**To go back,** stop the pnode as above. If the new version has changed the database, restore the backup. **Everything written since the backup is lost.**

```bash
gcloud sql backups list --instance=cyoda-db
```

```bash
BACKUP_ID=the-id-from-the-list
gcloud sql backups restore "$BACKUP_ID" --restore-instance=cyoda-db --quiet
```

Then start the earlier version, and check it as above:

```bash
OLD=0.10.0
set_env CYODA_IMAGE "ghcr.io/cyoda/cyoda:$OLD" && bash deploy-greeter.sh &&
  gcloud run services update cyoda --image="$CYODA_IMAGE" &&
  gcloud run services update cyoda --scaling=auto
```

A restore also brings back the passwords and client secrets of that time. If you changed one since the backup, change it again.

### Changing the list of compute nodes

The pnode reads the list, and all its secrets, once, when it starts. Edit `endpoints.yaml`, then:

```bash
store cyoda-endpoints < endpoints.yaml && restart_pnode
```

### Changing secrets

Each secret is changed by storing a new one and starting new instances.

| Secret | Commands | Meanwhile |
|---|---|---|
| Client secret of the compute node | the block of [step 7](#7-create-the-compute-nodes-client), then `bash deploy-greeter.sh` | callbacks can fail for up to a few minutes. To avoid this, use a second client: `cyoda help auth integration`, ROTATION. |
| Database password | the database block of [step 5](#5-create-the-secrets), then `restart_pnode` | the running pnode cannot open new connections |
| Signing key | the block below | all tokens end at once, and clients must fetch new ones |

```bash
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 | store cyoda-signing-key &&
  restart_pnode
```

Check with `check_callout`. The signing key can also be changed without ending the tokens in use: `cyoda help config auth`, *JWT signing keypair rotation*. If the key may have leaked, use this block.

## Long background work

A callout has an answer limit of 60 s at most, and the compute node gets CPU only while a callout is open. Work that takes longer belongs elsewhere:

1. A processor hands the job to [Cloud Tasks](https://cloud.google.com/tasks/docs) or starts a [Cloud Run job](https://cloud.google.com/run/docs/create-jobs), and answers at once. The entity waits in a state such as `RUNNING`.
2. The worker does the job. It is a service or job of its own, because requests to the compute node's service all go to the sidecar.
3. At the end the worker fires a manual transition of the entity, for example `PUT /api/entity/JSON/{id}/finish`. It calls the pnode's public address with a client of its own, not the sidecar.

Take care of three things:

- **The job can start although the operation is undone.** The processor starts the job before cyoda commits. Let the worker read the entity first, and try again later if it is not in the expected state.
- **The job can be started twice.** Build its name from your own data, for example an order number and its step. `requestId` is not enough: `cyoda help callout-endpoints`, *More than once*.
- **The worker can fail.** Give the waiting state a scheduled transition as a time limit. The pnode must then be always on.

If you have a backend already, it can be the worker. A Cloud Run service that works on after it has answered needs instance-based billing and a minimum of one instance.

## Logs

Both programs write to Cloud Logging. Google's own messages, such as refused requests and failed starts, are there too.

```bash
gcloud run services logs read cyoda --limit=50
gcloud run services logs read greeter --limit=50
gcloud run services logs read cyoda --log-filter='textPayload:"level=ERROR"' --freshness=1h
```

Cyoda writes the level into the text, as `level=ERROR`. The severity that Cloud Logging shows does not follow it, so filter by the text. For more detail set `CYODA_LOG_LEVEL=debug`. An error `500` has a `ticket`: search the log for it. Tokens and secrets are not logged.

## Troubleshooting

A client often sees only `503 COMPUTE_MEMBER_DISCONNECTED`, or `503 CALLOUT_FAILED` with a list of failed tries. The cause is in the log of one of the two services. `cyoda help errors CODE` explains each code.

| Symptom | Cause | Remedy |
|---|---|---|
| The deployment of `cyoda` fails: the container did not listen on its port | The pnode stopped at its start, or listens on `127.0.0.1` | Read its first `level=ERROR` line; it names the setting. Check `CYODA_HTTP_BIND_ADDRESS`. |
| Pnode log: cannot connect to the database | The role `roles/cloudsql.client`, `--add-cloudsql-instances`, or the address in `cyoda-db-url` is missing or wrong | Repeat steps 4 to 6. |
| Pnode log: `endpoint could not be reached` with `HTTP status 403` | Google refused the pnode at the compute node's service | Repeat the `run.invoker` command of [step 9](#9-deploy-the-compute-node). Check `login: google`. A new permission can need some minutes. |
| The same with `HTTP status 401` or `404` | `url` in the list is not the address of the service | Compare it with `echo "$CNODE_URL"`. |
| Pnode log: `failed to get a Google ID token` | The pnode does not run on Google Cloud, or has no service account | Deploy it with `--service-account`. |
| Greeter log: `caller of a callout refused` | The callout token is not meant for this compute node | `CYODA_SIDECAR_AUDIENCE` must be exactly the `url` in the list, `CYODA_SIDECAR_TENANT_ID` its `tenant`, and `CYODA_SIDECAR_CYODA_URL` the pnode that calls. |
| Greeter log: `cannot check the caller of a callout` | The sidecar cannot read the pnode's keys | Open `$PNODE_URL/api/.well-known/jwks.json`. Check `CYODA_SIDECAR_CYODA_URL`; it ends with `/api`. |
| `503 NO_COMPUTE_MEMBER_FOR_TAG` | No entry of the list has this tenant and tag | The entry's `tenant` must be the tenant of the client that made the request; one of its `tags` must be in `calculationNodesTags`. After a change of the list, store it and restart the pnode: [Changing the list](#changing-the-list-of-compute-nodes). |
| `503 DISPATCH_TIMEOUT`, "member not ready"; greeter log: `waiting for the application to accept connections` | The application does not listen on the port in `CYODA_SIDECAR_APP_URL`, or starts too slowly | Read the application's log. Compare the ports. See *Slow start* under [Load](#load). |
| `503 DISPATCH_TIMEOUT`, "no response" | The application took longer than the answer limit | Make it faster, raise `responseTimeoutMs` in the workflow (at most 60 s), or see [Long background work](#long-background-work). |
| Greeter log: `the application gave no answer to a callout` | The application crashed, or answered with an error status or not with JSON | Read the application's log. Answer a failure with `200` and `success: false`. |
| `400 WORKFLOW_FAILED` | Your code answered `success: false`, or its answer was not valid | The message is in the answer. |
| A callback gets `403 FORBIDDEN` | The application called another host name than `127.0.0.1`, or copied the headers `Origin` or `Sec-Fetch-Site` of another request, or sent an `Authorization` of its own without `ROLE_M2M` | Correct the request. Without `Authorization` the sidecar uses its client. |
| A callback gets `410 CALLOUT_SUPERSEDED` | The callout has ended: it was answered, timed out, or its connection broke | Stop the work. Finish all callbacks before you answer. |
| A callback gets `502 CALLBACK_FORWARD_FAILED` | The sidecar could not reach the pnode, or its client was refused | Read the greeter log. Check the client id and the tenant. If the client is refused, make a new secret: [Changing secrets](#changing-secrets). |
| `401` from the pnode for a token that worked | The token is older than 5 minutes, or signed with another key | Get a new token. |
| `429`, or requests that wait long | All request slots of the only pnode, or of all compute nodes, are taken | See [Load](#load). |
| `504` | The service's request timeout is too short | See [Request timeouts](#request-timeouts). |
| A scheduled transition does not fire | The pnode is asleep, or the run ended as `FAILED` | Set `--min-instances=1`. Look at `GET /api/scheduled-tasks`. |

## Cost

List prices in US dollars for the region `us-central1` (Iowa), read on Google's pages for [Cloud Run](https://cloud.google.com/run/pricing) and [Cloud SQL](https://cloud.google.com/sql/pricing) on 2026-12-30. A month has 730 hours.

| Per month | Always on | Asleep when idle |
|---|---|---|
| Pnode, 1 vCPU and 1 GiB, instance-based: $0.000018 per vCPU-second, $0.000002 per GiB-second | 52.56 | 6.34 |
| Compute node, 1 GiB and 2 vCPU for both containers, request-based: $0.000024 per vCPU-second, $0.0000025 per GiB-second, $0.40 per million requests | 2.57 | 2.57 |
| Cloud SQL `db-g1-small`: $0.035 per hour | 25.55 | 25.55 |
| 10 GiB of SSD storage and 10 GiB of backups | 2.50 | 2.50 |
| **Sum** | **83.18** | **36.96** |

Assumptions:

- The sleeping pnode is awake for 4 hours on 22 days: 88 hours. Count the time until Cloud Run stops the idle instance, up to 15 minutes after each last request. One hour awake costs $0.072.
- 100,000 callouts, each 0.5 s, no two at the same time. Callouts that overlap in one instance share its cost. The start of an instance is charged too and is not included.
- Not included: taxes, discounts, traffic to the internet, images, logs and secrets. Traffic between the two services in one region is free.
- Cloud Run's free tier, once per billing account, is not subtracted. For instance-based billing it takes off up to $5.22 a month.

**When nobody uses it,** it costs $80.61 a month always on, and $28.05 asleep: the pnode if it is on, the database, storage and backups. The compute node then costs nothing. The database is always on. A database for production with 1 vCPU and 3.75 GiB costs $49.31 instead of $25.55, and twice that with a standby.

Calculate your own case with [Google's calculator](https://cloud.google.com/products/calculator). Set a [budget alert](https://cloud.google.com/billing/docs/how-to/budgets) for the project.

## What was measured

On 2026-12-30 a prototype of this setup ran on Cloud Run, in one region, with a very small Node.js application and instances of 1 vCPU.

| | Result |
|---|---|
| Operation with one callout and its callbacks | median about 0.10 s at the pnode, of which the callout about 0.04 s |
| The same with the compute node starting from zero (one measurement) | 1.3 s, of which the callout about 1.0 s |
| New revision of the pnode under load | 39 operations, none failed |
| New revision of the compute node under load | 61 operations, none failed |
| Callout without any traffic for 45 s | not cut off |
| Callback with a body of 8 MB | passed |

Not measured on Google Cloud: several compute-node instances under load, a start with both pnode and compute node asleep, criteria, schedule functions, and gRPC callbacks. Your application's own start time adds to these numbers.

## Remove everything

If the project holds nothing else, delete it. This ends all its costs. Google keeps a deleted project for 30 days, in which you can restore it.

```bash
gcloud projects delete "$PROJECT"
```

To keep the project, delete the parts. **This deletes the database with all its data, without asking.**

```bash
gcloud run services delete greeter --quiet
gcloud run services delete cyoda --quiet
gcloud sql instances delete cyoda-db --quiet
gcloud artifacts repositories delete apps --location="$REGION" --quiet
for s in cyoda-signing-key cyoda-db-url cyoda-endpoints greeter-client-secret; do
  gcloud secrets delete "$s" --quiet
done
gcloud projects remove-iam-policy-binding "$PROJECT" \
  --member="serviceAccount:$PNODE_SA" --role=roles/cloudsql.client --condition=None
gcloud iam service-accounts delete "$PNODE_SA" --quiet
gcloud iam service-accounts delete "$CNODE_SA" --quiet
rm -r ~/cyoda-run
```

Backups can outlive the instance. This lists them; delete each with `gcloud sql backups delete NAME`:

```bash
gcloud sql backups list --instance=-
```
