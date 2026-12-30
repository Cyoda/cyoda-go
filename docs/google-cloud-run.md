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

**One pnode instance only.** Run the pnode with a maximum of one instance. Several pnodes form a cluster and must reach each other directly, which instances of a Cloud Run service cannot do. During a deployment the old and the new instance run side by side for a short time. That works: they share the work through the database. To run several pnodes, use Kubernetes (`cyoda help helm`).

## Decide: always on, or asleep when idle

| | Always on | Asleep when idle |
|---|---|---|
| Minimum instances of the pnode | 1 | 0 |
| First request after a pause | normal | waits until the pnode has started |
| Scheduled transitions | fire on time | fire only while the pnode is awake |
| Choose it for | workflows with schedules that must be on time; steady use | workflows without schedules; development, occasional use |

A pnode that is asleep does nothing at all. A scheduled transition that falls due waits until a request wakes the pnode. If the schedule has a time limit (`timeoutMs`) and the limit has passed by then, it never fires. A Cloud Scheduler job that calls `/api/health` can wake the pnode at set times.

**Billing setting of the pnode: always instance-based** (`--no-cpu-throttling`), in both columns. Cloud Run's other setting, request-based billing, gives an instance CPU only while it handles a request. The pnode also works between requests: it fires schedules, runs asynchronous searches, and re-reads its signing keys. Without CPU for ten minutes it refuses every token with `401` until it has read the keys again. With instance-based billing and a minimum of 0, an instance still stops at most 15 minutes after its last request.

**Billing setting of the compute node: request-based**, the default. All its work happens within a request: the callout. While no callout is open it costs next to nothing. If your application goes on working after it has answered, read [Long background work](#long-background-work).

## Set up

Run the commands in [Cloud Shell](https://cloud.google.com/shell/docs), which has `gcloud`, Docker, `openssl`, `jq` and `curl` ready. On your own Linux computer you need these programs and `bash`. You need the role Owner in the project, and the project must have billing enabled.

### 1. Set the variables

Choose the [region](https://cloud.google.com/run/docs/locations) and replace `your-project-id`. `TENANT` is the name under which cyoda keeps your data apart from that of others: up to 100 letters, digits, `.`, `_` and `-`, the first a letter or digit, and neither `SYSTEM` nor `PLATFORM`. It is visible in addresses and logs, so put nothing personal in it. `CYODA_IMAGE` is the cyoda program for both services; 0.10.0 is the first release that can do this.

```bash
mkdir -p ~/cyoda-run && cd ~/cyoda-run
cat > env.sh <<'END'
export PROJECT=your-project-id
export REGION=us-central1
export TENANT=acme
export CYODA_IMAGE=ghcr.io/cyoda/cyoda:0.10.0

export CLOUDSDK_CORE_PROJECT=$PROJECT CLOUDSDK_RUN_REGION=$REGION
export PROJECT_NUMBER=$(gcloud projects describe "$PROJECT" --format='value(projectNumber)')
export PNODE_URL=https://cyoda-$PROJECT_NUMBER.$REGION.run.app
export CNODE_URL=https://greeter-$PROJECT_NUMBER.$REGION.run.app
export PNODE_SA=cyoda-pnode@$PROJECT.iam.gserviceaccount.com
export CNODE_SA=cyoda-greeter@$PROJECT.iam.gserviceaccount.com
export DB_CONNECTION=$PROJECT:$REGION:cyoda-db
export APP_IMAGE=$REGION-docker.pkg.dev/$PROJECT/apps/greeter

# The cyoda program, for example: cyoda help run
cyoda() { docker run --rm "$CYODA_IMAGE" "$@"; }
# Prints a cyoda admin token that is valid for five minutes.
cyoda_token() {
  CYODA_JWT_SIGNING_KEY=$(gcloud secrets versions access latest --secret=cyoda-signing-key) \
    docker run --rm -e CYODA_JWT_SIGNING_KEY "$CYODA_IMAGE" \
    token --tenant "$TENANT" --roles ROLE_ADMIN,ROLE_M2M
}
# curl with such a token. The token does not appear on a command line.
api() { curl --fail-with-body -sS -H @- "$@" <<<"Authorization: Bearer $(cyoda_token)"; }
END
nano env.sh       # put in your values
source env.sh
echo "$PNODE_URL" # must show a number after "cyoda-"
```

Cloud Shell forgets variables when it disconnects. Then run `cd ~/cyoda-run && source env.sh` again. The file also defines three commands used below: `cyoda`, `cyoda_token` and `api`. `cyoda help TOPIC` shows cyoda's manual.

Cloud Run derives a service's address from its name, the project number and the region. That is why both addresses are known before the services exist.

For production, check the signature of the cyoda image and set `CYODA_IMAGE` to its digest: see *Container image* in [`cyoda help install`](../cmd/cyoda/help/content/install.md).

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
gcloud sql databases create cyoda --instance=cyoda-db
```

`db-g1-small` is a small shared machine without a service-level agreement from Google. For production, replace `--tier=db-g1-small` by `--cpu=1 --memory=3840MiB` or more, and add `--availability-type=regional` for a standby in a second zone. The instance has a public address, but no network is allowed to connect to it. Cloud Run connects through Google's own encrypted connection, which checks the service account.

Cyoda needs PostgreSQL 18; 17 is the oldest version that works.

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

**The signing key.** The pnode signs all its tokens with it. Whoever has it can do everything in cyoda. The key goes straight into Secret Manager.

```bash
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 |
  gcloud secrets create cyoda-signing-key --data-file=-
```

**The database user and the database address.** The password is made here and stored only in the secret.

```bash
(
  umask 077
  PW=$(openssl rand -hex 24)
  printf -- '--password: "%s"\n' "$PW" > db-user.yaml
  gcloud sql users create cyoda --instance=cyoda-db --flags-file=db-user.yaml &&
    printf 'postgres://cyoda:%s@/cyoda?host=/cloudsql/%s' "$PW" "$DB_CONNECTION" |
    gcloud secrets create cyoda-db-url --data-file=-
  rm -f db-user.yaml
)
```

**The list of compute nodes.** It holds no secret, but Secret Manager is the simplest way to give a Cloud Run service a file.

```bash
gcloud secrets create cyoda-endpoints --data-file=- <<END
endpoints:
  - name: greeter
    tenant: $TENANT
    tags: [greeter]
    url: $CNODE_URL
    login: google
END
```

`login: google` tells the pnode to prove its Google identity to the compute node's service. The [callout-endpoints](../cmd/cyoda/help/content/callout-endpoints.md) topic explains every field.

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

At its first start the pnode creates its tables. Check it:

```bash
curl -sS "$PNODE_URL/api/health"    # {"status":"UP"}
api "$PNODE_URL/api/account"        # shows your tenant and the two roles
```

### 7. Create the compute node's client

A **client** is an account for a program: an id and a secret. The compute node makes its callbacks with it. Cyoda shows the secret once, so the commands put it into Secret Manager without printing it.

```bash
CLIENT=$(api -X POST "$PNODE_URL/api/clients?clientId=greeter-node")
jq -r .client_id <<<"$CLIENT"       # greeter-node
jq -j .client_secret <<<"$CLIENT" | gcloud secrets create greeter-client-secret --data-file=-
unset CLIENT
gcloud secrets add-iam-policy-binding greeter-client-secret \
  --member="serviceAccount:$CNODE_SA" --role=roles/secretmanager.secretAccessor
```

If the second line does not print `greeter-node`, stop: the client was not created. Look at the answer of the first line.

Your own programs that call cyoda get clients in the same way. See [`cyoda help auth clients`](../cmd/cyoda/help/content/auth/clients.md).

### 8. Build the application

This application has one processor, `greet`. It reads the entity from cyoda with a callback and adds a greeting.

```bash
cat > app.mjs <<'END'
import http from 'node:http';
import { randomUUID } from 'node:crypto';

const CYODA = 'http://127.0.0.1:8091/api'; // the sidecar's callback port

async function greet(request, token) {
  // A callback in the transaction of the callout. The sidecar adds the login.
  const res = await fetch(`${CYODA}/entity/${request.entityId}`, { headers: { 'X-Tx-Token': token } });
  const entity = await res.json();
  if (!res.ok) throw new Error(entity.detail);
  return { ...entity.data, greeting: `Hello, ${entity.data.name}` };
}

async function serve(req, res) {
  if (req.method === 'GET') return res.end('ok'); // the health check
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const request = JSON.parse(Buffer.concat(chunks).toString('utf8'));
  const answer = { id: randomUUID(), requestId: request.requestId, entityId: request.entityId, success: true };
  try {
    if (request.processorName !== 'greet') throw new Error('unknown processor');
    answer.payload = { type: 'JSON', data: await greet(request, req.headers['ce-cyodatxtoken']) };
  } catch (err) {
    answer.success = false;
    answer.error = { code: 'FAILED', message: err.message, retryable: false };
  }
  res.writeHead(200, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(answer));
}

const server = http.createServer((req, res) => serve(req, res).catch(() => res.destroy()));
server.listen(9000, '0.0.0.0');
process.on('SIGTERM', () => server.close()); // takes nothing new, finishes what is open
END

cat > Dockerfile <<'END'
FROM node:22-alpine
COPY app.mjs /app.mjs
USER node
CMD ["node", "/app.mjs"]
END

gcloud artifacts repositories create apps --repository-format=docker --location="$REGION"
gcloud auth configure-docker "$REGION-docker.pkg.dev" --quiet
docker build --platform=linux/amd64 -t "$APP_IMAGE:1" .
docker push "$APP_IMAGE:1"
```

The [callout-endpoints](../cmd/cyoda/help/content/callout-endpoints.md) topic is the contract for your own application, with criteria and schedule functions.

### 9. Deploy the compute node

The service has two containers, so it is written as a file.

```bash
cat > greeter.yaml <<END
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
          volumeMounts:
            - {name: client, mountPath: /secrets/client}
          resources:
            limits: {cpu: "1", memory: 512Mi}
        - name: app
          image: $APP_IMAGE:1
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
END
gcloud run services replace greeter.yaml
```

What matters in this file:

- **Only one container has `ports`.** It gets all requests from outside: the sidecar. The name `h2c` makes Cloud Run speak HTTP/2 to it, which callouts need.
- **The sidecar listens on `0.0.0.0`,** or Cloud Run cannot reach it. No request from outside reaches the application's port 9000.
- **The application calls `127.0.0.1:8091`** for callbacks. The containers of an instance share this address. Do not write `localhost`.
- **The application has probes of its own.** The sidecar's port is open before the application listens, so a check of that port says nothing about the application. The sidecar waits for the application once, at its start, and does not watch it afterwards. The liveness probe replaces an instance whose application hangs.
- **No start order is set.** Both containers start at the same time, and the sidecar takes no callout before the application listens.
- **`CYODA_SIDECAR_AUDIENCE` and `url` in the list are the same text.**

[`cyoda help cli sidecar`](../cmd/cyoda/help/content/cli/sidecar.md) lists the sidecar's settings.

**Let the pnode call it, and nobody else.**

```bash
gcloud run services add-iam-policy-binding greeter \
  --member="serviceAccount:$PNODE_SA" --role=roles/run.invoker
curl -s -o /dev/null -w '%{http_code}\n' "$CNODE_URL"    # 403: strangers are refused
```

### 10. Check the whole path

Register a model from a sample, lock it, and give it a workflow that calls `greet` for each new entity.

```bash
JSON='Content-Type: application/json'
api -X POST -H "$JSON" -d '{"name":"Ada","greeting":"Hello"}' \
  "$PNODE_URL/api/model/import/JSON/SAMPLE_DATA/visitor/1"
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
api -X POST -H "$JSON" -d @workflow.json "$PNODE_URL/api/model/visitor/1/workflow/import"
```

Create an entity and read it.

```bash
ID=$(api -X POST -H "$JSON" -d '{"name":"Grace","greeting":""}' \
  "$PNODE_URL/api/entity/JSON/visitor/1" | jq -r '.[0].entityIds[0]')
api "$PNODE_URL/api/entity/$ID" | jq '{state: .meta.state, data}'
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

The callout, the callback and the database work. If something else comes, go to [Troubleshooting](#troubleshooting).

## Settings and sizes

### Request timeouts

Cloud Run ends a request that takes longer than the service's timeout, at most 60 minutes, and answers `504`. The pnode may still complete the operation. So after a `504`, read the entity before you send a write again. Set both timeouts above the longest time that cyoda allows.

| Service | Must cover | At the defaults | Set here |
|---|---|---|---|
| Compute node | one try: the ready time + the longest answer limit | 20 s + 60 s = 80 s | 120 s |
| Pnode | all callouts that one request waits for, one after another | 176.75 s for one callout; 296.75 s if a workflow sets the longest answer limit | 600 s, enough for two |

For other settings:

- compute node: `CYODA_CALLOUT_READY_TIMEOUT_MS` + `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`, and some seconds more;
- one callout at the pnode: (`CYODA_RETRY_FIXED_NUM_RETRIES` + 1) × answer limit + `CYODA_DISPATCH_WAIT_TIMEOUT` (5 s) + `CYODA_CALLOUT_HANDOVER_ALLOWANCE` (30 s) + ready time (20 s) + pauses between tries (1.75 s for four tries). Multiply by the callouts of the longest request.

These are limits for bad days. A normal callout takes as long as your code does. Your clients need a timeout at least as long as the pnode's. See [`cyoda help config grpc`](../cmd/cyoda/help/content/config/grpc.md).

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

### gRPC clients of the pnode

The pnode here serves REST only. If programs call it by gRPC, turn on both settings together:

```bash
gcloud run services update cyoda --use-http2 --update-env-vars=CYODA_HTTP_SERVE_GRPC=true
```

`--use-http2` makes Cloud Run speak HTTP/2 to the container for every request, and without `CYODA_HTTP_SERVE_GRPC` the pnode does not understand it. REST clients that use HTTP/1.1 go on as before, because Cloud Run stands between. Callbacks in the transaction of a callout need neither setting, gRPC included: they come on the callout's own connection. A compute node that dials in by gRPC keeps a request open, so the pnode never sleeps, and it must connect again when the request timeout ends the stream.

### Changing the list of compute nodes

The pnode reads the list, and all its secrets, once, when it starts. Edit the list, store it, and start a new revision:

```bash
gcloud secrets versions access latest --secret=cyoda-endpoints > endpoints.yaml
nano endpoints.yaml
gcloud secrets versions add cyoda-endpoints --data-file=endpoints.yaml
gcloud run services update cyoda --update-env-vars="RESTARTED=$(date +%s)"
```

The last command has no other effect than a restart. Use it also after changing another secret of the pnode.

### Another database

Any PostgreSQL 18 works if the pnode can reach it: put its address into the secret `cyoda-db-url` and leave out `--add-cloudsql-instances`. Neon is a PostgreSQL service that itself stops when idle, so it saves money only where the pnode sleeps; a pnode that is awake asks the database for work every second. Neon runs in another cloud than Google's, so every statement travels further. It has not been tested with this setup.

## Who may call what

| Door | Who checks | What it protects against |
|---|---|---|
| Pnode | cyoda: every request needs a token that cyoda signed | strangers, and one tenant reading another's data. Google's own check is off (`--no-invoker-iam-check`), because your clients have cyoda tokens and no Google identity. |
| Compute node, first check | Google: only the pnode's service account may invoke the service | strangers never reach your containers, start no instances and cause no cost |
| Compute node, second check | the sidecar: each call must carry a token signed by your pnode, for this address and this tenant | another program that may invoke the service by mistake, and work of another tenant |
| Callback port | open only inside the instance | everyone outside. Whoever reaches it acts as the compute node. |

The pnode is on the public internet. Its token endpoint must answer callers that have no token yet, and nothing here limits how often one address may try. For production, put a Google load balancer with a Cloud Armor rate limit for the path `^/api/tenants/[^/]+/oauth/token$` in front, set `--ingress=internal-and-cloud-load-balancing`, and give your clients and the sidecar (`CYODA_SIDECAR_CYODA_URL`) the load balancer's address.

## When instances stop

Cloud Run can stop an idle instance at any time, one that is kept as a minimum too. It sends SIGTERM and ends the instance 10 seconds later. This time cannot be changed. An instance that still handles requests normally gets time to finish them first.

**Pnode.** [`cyoda help run`](../cmd/cyoda/help/content/run.md) (SHUTDOWN TIMING) gives much longer times for a complete shutdown, up to 396.75 s with compute nodes at addresses. On Cloud Run they do not apply; after 10 s everything ends. What this means:

- **Operations of clients** are requests, so Cloud Run lets them finish before it stops the instance. In the rare case that it does not, the client gets an error. The database undoes what was not committed.
- **Scheduled transitions** are not requests, and Cloud Run does not wait for them. `CYODA_SCHEDULER_SHUTDOWN_DRAIN=2s` makes the pnode give up such work after 2 s, so that it can hand it back within the 10 s, and the next pnode starts it at once. With the default of 20 s the time would run out first, and the next pnode would wait 2 minutes before it takes over.
- **Processors in scheduled transitions** should be safe to repeat and marked `"idempotent": true`. A run that was cut while another kind of processor was working ends as `FAILED` and is not repeated. `GET /api/scheduled-tasks` lists such runs.
- **Callbacks during the stop.** A callback on the callout's own connection still works over REST. A new gRPC callback is refused.

**Compute node.** On SIGTERM the sidecar takes no new callout and gives the open ones up to 10 s. The application gets SIGTERM at the same moment. It must finish what is open before it exits, as the example does.

## Upgrades and going back

### A new version of your application

Build and push the image with a new tag, put the tag into `greeter.yaml`, and deploy. Callouts in progress finish on the old instances.

```bash
docker build --platform=linux/amd64 -t "$APP_IMAGE:2" . && docker push "$APP_IMAGE:2"
sed -i "s|$APP_IMAGE:1|$APP_IMAGE:2|" greeter.yaml
gcloud run services replace greeter.yaml
```

If a workflow uses a new processor, deploy the application first and import the workflow afterwards.

To go back, put the old tag into `greeter.yaml` and deploy again.

### A new setting of the pnode

`gcloud run services update cyoda …` starts a new instance, sends new requests to it, and stops the old one. To go back at once, send the traffic to an earlier revision:

```bash
gcloud run revisions list --service=cyoda
gcloud run services update-traffic cyoda --to-revisions=REVISION=100
```

Later deployments get no traffic until you run `gcloud run services update-traffic cyoda --to-latest`. An earlier revision reads the newest version of the secrets.

### A new version of cyoda

Read the release notes first. A new version can change the database when it starts. No earlier version may run during that change, and none can start on the changed database. So stop the pnode, make a backup, and use the same version for the pnode and the sidecar. Cyoda is not available meanwhile.

```bash
OLD_IMAGE=$CYODA_IMAGE
nano env.sh && source env.sh                       # set the new CYODA_IMAGE
gcloud run services update cyoda --scaling=0       # stops the pnode
curl -s "$PNODE_URL/api/health"                    # repeat until it no longer says UP; then wait a minute
gcloud sql backups create --instance=cyoda-db --description="before the upgrade"
sed -i "s|$OLD_IMAGE|$CYODA_IMAGE|" greeter.yaml
gcloud run services replace greeter.yaml
gcloud run services update cyoda --image="$CYODA_IMAGE"
gcloud run services update cyoda --scaling=auto    # starts the new version
curl -sS "$PNODE_URL/api/health"
```

The new image is set while the pnode is stopped, so the earlier version never meets the changed database. All other settings stay. If you sent the traffic to an earlier revision before, run `gcloud run services update-traffic cyoda --to-latest` before the last `--scaling` command. A pnode has 30 s to connect and change the database (`CYODA_STARTUP_TIMEOUT`). For a large database, raise it for this deployment if the release notes say that the change takes long; Cloud Run waits 4 minutes for the start. If the change is interrupted, the pnode refuses to start and its log says `dirty`: see [`cyoda help cli migrate`](../cmd/cyoda/help/content/cli/migrate.md).

If the release notes say that the database does not change, going back needs only the earlier image. Otherwise restore the backup. **Everything written since the backup is lost.**

```bash
gcloud run services update cyoda --scaling=0
gcloud sql backups list --instance=cyoda-db
gcloud sql backups restore BACKUP_ID --restore-instance=cyoda-db
```

Then set the earlier image in `env.sh` and `greeter.yaml`, and deploy both services as above, without a new backup.

## Long background work

A callout has an answer limit of 60 s at most, and the compute node gets CPU only while a callout is open. Work that takes longer belongs elsewhere:

1. A processor hands the job to [Cloud Tasks](https://cloud.google.com/tasks/docs) or starts a [Cloud Run job](https://cloud.google.com/run/docs/create-jobs), and answers at once. The entity now waits in a state such as `RUNNING`.
2. The worker does the job. It is a service or job of its own, because requests to the compute node's service all go to the sidecar.
3. At the end the worker fires a manual transition of the entity, for example `PUT /api/entity/JSON/{id}/finish`. It calls the pnode's public address with a client of its own, not the sidecar.

Take care of three things:

- **The job can start although the operation is undone.** The processor starts the job before cyoda commits. Let the worker read the entity first, and try again later if it is not in the expected state.
- **The job can be started twice.** `requestId` is the same for all tries of one callout only. When a client repeats its request, or a scheduled transition runs again, the callout is a new one. Build the job's name from your own data, for example an order number and its step.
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
| Pnode log: `endpoint could not be reached` with `HTTP status 403` | Google refused the pnode at the compute node's service | Repeat the `run.invoker` command of step 9. Check `login: google`. A new permission can need some minutes. |
| The same with `HTTP status 401` or `404` | `url` in the list is not the address of the service | Compare it with `echo "$CNODE_URL"`. |
| Pnode log: `failed to get a Google ID token` | The pnode does not run on Google Cloud, or has no service account | Deploy it with `--service-account`. |
| Greeter log: `caller of a callout refused` | The callout token is not meant for this compute node | `CYODA_SIDECAR_AUDIENCE` must be exactly the `url` in the list, `CYODA_SIDECAR_TENANT_ID` its `tenant`, and `CYODA_SIDECAR_CYODA_URL` the pnode that calls. |
| Greeter log: `cannot check the caller of a callout` | The sidecar cannot read the pnode's keys | Open `$PNODE_URL/api/.well-known/jwks.json`. Check `CYODA_SIDECAR_CYODA_URL`; it ends with `/api`. |
| `503 NO_COMPUTE_MEMBER_FOR_TAG` | No entry of the list has this tenant and tag | The entry's `tenant` must be the tenant of the client that made the request; one of its `tags` must be in `calculationNodesTags`. Restart the pnode after a change. |
| `503 DISPATCH_TIMEOUT`, "member not ready"; greeter log: `waiting for the application to accept connections` | The application does not listen on the port in `CYODA_SIDECAR_APP_URL`, or starts too slowly | Read the application's log. Compare the ports. See *Slow start* under [Load](#load). |
| `503 DISPATCH_TIMEOUT`, "no response" | The application took longer than the answer limit | Make it faster, raise `responseTimeoutMs` in the workflow (at most 60 s), or see [Long background work](#long-background-work). |
| Greeter log: `the application gave no answer to a callout` | The application crashed, or answered with an error status or not with JSON | Read the application's log. Answer a failure with `200` and `success: false`. |
| `400 WORKFLOW_FAILED` | Your code answered `success: false`, or its answer was not valid | The message is in the answer. |
| A callback gets `403 FORBIDDEN` | The application called another host name than `127.0.0.1`, or copied the headers `Origin` or `Sec-Fetch-Site` of another request, or sent an `Authorization` of its own without `ROLE_M2M` | Correct the request. Without `Authorization` the sidecar uses its client. |
| A callback gets `410 CALLOUT_SUPERSEDED` | The callout has ended: it was answered, timed out, or its connection broke | Stop the work. Finish all callbacks before you answer. |
| A callback gets `502 CALLBACK_FORWARD_FAILED` | The sidecar could not reach the pnode, or its client was refused | Read the greeter log. Check the client id, the secret and the tenant. |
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
- Not included: taxes, discounts, traffic to the internet, images, logs, secrets, and the public address of the database while it is stopped. Traffic between the two services in one region is free.
- Cloud Run's free tier, once per billing account, is not subtracted. For instance-based billing it takes off up to $5.22 a month.

The database is always on: only the pnode and the compute node can sleep. A database for production with 1 vCPU and 3.75 GiB costs $49.31 instead of $25.55, and twice that with a standby.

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

To keep the project, delete the parts. **This deletes the database with all its data.** Cloud SQL backups can outlive the instance; list them with `gcloud sql backups list --instance=-`.

```bash
gcloud run services delete greeter
gcloud run services delete cyoda
gcloud sql instances delete cyoda-db
gcloud artifacts repositories delete apps --location="$REGION"
for s in cyoda-signing-key cyoda-db-url cyoda-endpoints greeter-client-secret; do
  gcloud secrets delete "$s"
done
gcloud projects remove-iam-policy-binding "$PROJECT" \
  --member="serviceAccount:$PNODE_SA" --role=roles/cloudsql.client --condition=None
gcloud iam service-accounts delete "$PNODE_SA"
gcloud iam service-accounts delete "$CNODE_SA"
rm -r ~/cyoda-run
```
