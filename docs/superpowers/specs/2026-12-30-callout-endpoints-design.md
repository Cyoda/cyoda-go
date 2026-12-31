# Callouts to configured endpoints, and the sidecar — design

Issue: #787. Milestone v0.10.0. Branch `feat/callout-endpoints` from release/v0.10.0 72c48367.
Related, not part of this: #788 (several nodes that cannot reach each other), #636, #640, #646.

Words: a **pnode** is a cyoda node; a **cnode** is a compute node; the **application** is the user's own code in
a cnode; a **try**, a **hand-off**, a **pass** (transaction token) and a **callback** are as in
`docs/ARCHITECTURE.md` §3.8 and §4.3. A **dial-in member** is a cnode that opens `startStreaming`. An
**endpoint** is a cnode that a pnode calls at a configured address.

## 1. Intent

A cnode opens a stream to a pnode and keeps it open. A platform that starts containers on request and stops
idle ones, such as Google Cloud Run, does not suit that: the cnode must run all the time, and the open stream
keeps the pnode awake too.

With this feature the pnode calls the cnode. An operator lists cnode addresses in a file. For each try the
pnode opens one gRPC stream to such an address and hands the work over on it; the callbacks of the try come
back on the same stream. A sidecar beside the application turns the stream into plain HTTP on localhost, so the
application needs neither gRPC nor a cyoda library.

**Goals**

- A cnode runs behind a URL, scales to zero, and can be a plain web service in any language.
- Processors, function criteria and schedule functions work this way; callbacks work over REST and gRPC.
- Every guarantee of a callout stays: tenant isolation, a new fencing number per try, the rule for when another
  try is allowed, callback scopes, rollback, answer limits, client-visible error codes.
- Workflow definitions do not change. No workflow field depends on the transport.
- Dial-in members keep working unchanged, alone or beside endpoints, on one node and in a cluster.

**Non-goals**

- Several pnodes over one database that cannot reach each other. Callbacks already work there (§4); caches and
  signing keys do not.
- Managing endpoints over the API, or changing the list without a restart.
- Waking a sleeping pnode for scheduled work.

**Anti-goals:** a "Cloud Run mode" switch; a second implementation of authentication, joining or error answers
for callbacks; a fallback that runs a callback outside its transaction.

## 2. The operator's list

`CYODA_CALLOUT_ENDPOINTS_FILE` names a YAML file, read once at startup. Unset: no endpoints.

```yaml
endpoints:
  - name: orders            # shown to clients as the member id
    tenant: acme
    tags: [orders, billing]
    url: https://orders-cnode.example.com
    login: google           # google | none
```

Startup fails on: a file that is missing, unreadable or not valid YAML; an unknown key; an unknown `login`; a
missing field; empty `tags`, or a tag that is empty, given twice, holds a comma, or begins or ends with
whitespace, because no `calculationNodesTags` can name it; an invalid tenant id; a `url` that is not `http` or
`https`, or that has a user, a path (a trailing slash included), a query, a fragment, an upper-case host or its
scheme's default port; two entries with the same tenant and name. An `http` URL that is not loopback logs a WARN,
because everything on the stream then travels in clear, access tokens included.

`login: google` sends a Google-signed ID token for the URL, from the metadata server, in
`x-serverless-authorization`; a private Cloud Run service checks it. The token is cached until shortly before it
expires.

An endpoint is a candidate for its tenant and tags at all times, by the tag rule of dial-in members. No callout,
a scheduled one included, may start before the doors that serve its callbacks exist, so the scheduler starts after
them. It is not
advertised to peers: every node has the same list, so handing work to a peer to reach an endpoint gains nothing.
A node that runs a hand-over for a peer uses its dial-in members only. Endpoints are therefore always called by
the node that owns the callout.

Endpoints are the operator's word. Deleting the cnode's M2M client stops its callbacks once the
tokens already issued expire, but not the callouts to it; removing the entry and restarting does. The help topic says so.

## 3. One try

`proto/cyoda/` gains a service `CalloutService` with one method,
`callout(stream CalloutFrame) returns (stream CalloutFrame)`. The pnode is the client; one stream is one try.

| Frame | Direction | Meaning |
|---|---|---|
| `ready` | cnode → pnode | always first: the cnode can take the work |
| `work` | pnode → cnode | the callout's CloudEvent, the same one a dial-in member gets |
| `answer` | cnode → pnode | the response CloudEvent, the same one a dial-in member sends; ends the try |
| `not_delivered` | cnode → pnode | the application was not reached; ends the try |
| `app_failed` | cnode → pnode | the application's HTTP answer is not an answer: status and a reason code; ends the try |
| `tunnel` | both | the callback connection (§4) |

1. The pnode opens the stream and waits for `ready`.
2. It draws the fencing number before the try, as today, and mints the pass when `ready` has arrived.
3. It sends `work`. This is the hand-off; the answer limit starts here.
4. The first of `answer`, `not_delivered`, `app_failed`, the end of the stream or the answer limit ends the try.
   The pnode then closes the stream, and the sidecar cancels its request to the application if one is open.

A frame that is unknown or out of order ends the try as a lost stream.

**Waiting for `ready`** does not use the answer limit, because a cold start is not the application's work.
`CYODA_CALLOUT_READY_TIMEOUT_MS` (default 20000, at least 1) is one budget for all tries of a callout. When it
is used up, no further try of an endpoint starts.

**What a failed try means.** The kinds and the rule for another try are the existing ones
(`contract.CalloutFailureKind`).

| What happened | Kind | Client's answer when it was the only try |
|---|---|---|
| no connection; TLS, Google login or callout token refused; stream lost before `work` | NoHandOff | 503 `COMPUTE_MEMBER_DISCONNECTED`, retryable |
| no `ready` within the budget | NoHandOff | 503 `DISPATCH_TIMEOUT`, retryable |
| `not_delivered` | NoHandOff | 503 `COMPUTE_MEMBER_DISCONNECTED`, retryable |
| `not_delivered` on a stream that has carried a callback | NoAnswer | 503 `COMPUTE_MEMBER_DISCONNECTED`, retryable |
| stream lost after `work` | NoAnswer | 503 `COMPUTE_MEMBER_DISCONNECTED`, retryable |
| no answer within the answer limit | NoAnswer | 503 `DISPATCH_TIMEOUT`, retryable |
| `app_failed`: status 5xx, or the connection to the application lost after it was opened | NoAnswer | 503 `COMPUTE_MEMBER_DISCONNECTED`, retryable |
| `app_failed`: any other status, a redirect included; not JSON; larger than the limit | Terminal | 400 `WORKFLOW_FAILED` |
| `answer` that cannot be read, or whose `requestId` is missing or not the callout's | Terminal | 400 `WORKFLOW_FAILED` |
| `answer` of another callout's kind, for example a criterion's to a processor; a dial-in member's too | Terminal | 400 `WORKFLOW_FAILED` |
| `work` larger than 16 MiB: not sent, and no stream is opened | Terminal | 400 `WORKFLOW_FAILED` |
| the pnode is stopping and breaks the stream off | Terminal | 503 `COMPUTE_MEMBER_DISCONNECTED`, retryable |
| `answer` with `success: false` | MemberFailed | 400 `WORKFLOW_FAILED`, the member's `retryable` |

After several tries the existing rule decides: a last failure that forbids another try is answered with its own
code, and `CALLOUT_FAILED` is the answer when more than one try failed and the tries or the time ran out.
`not_delivered` counted as NoHandOff
leaves the try's "handed off" flag false, so `contract.NoHandOffProof` holds and a scheduled run is not treated
as possibly run. Client text names the endpoint by `name`, never by URL.

A failure to reach an endpoint is logged at ERROR with tenant, name and cause. No log line holds a token.

**Sizes.** `work` and `answer` may be 16 MiB each, set on both ends, which leaves room for a 10 MiB entity and
its envelope.

**Connections.** A pnode opens connections to an endpoint when needed and shares them between streams. Three
properties are required, and gRPC's defaults give none of them:
- each try makes its own attempt to connect when no connection works; it never fails on an earlier attempt's
  error or waits out an earlier backoff;
- a stream never queues behind the server's limit of streams per connection; another connection is opened;
- no keep-alive traffic, so an idle connection keeps neither side awake.

## 4. Callbacks on the stream

**Why on the stream.** A callback must reach the pnode that holds the transaction. In a cluster the public
doors forward it there. On Cloud Run they cannot: instances of a service have no addresses of their own, and
two run side by side during every rollout even when the maximum is one. A callback to the public URL then
reaches the wrong instance part of the time and fails. The stream always ends at the right one. It is also what
lets #788 add nodes later without touching callouts.

**How.** The `tunnel` frames of a stream carry one ordinary HTTP/2 connection. The cnode is its client, the pnode
its server. HTTP/2 brings concurrent requests, flow control, cancellation and trailers, so nothing of that is
defined here. gRPC calls are HTTP/2 requests and need no treatment of their own. Neither side may stop reading
`tunnel` frames while an `answer` can still arrive.

The pnode serves the inner connection from its existing doors, in process: a REST request by the public HTTP
handler chain, a gRPC request by the gRPC server, over an in-memory listener so that a graceful stop drains it.
Authentication, `ROLE_M2M`, the joined transaction, all limits and all error answers are therefore those of the
public doors. No read or write timeout applies to the inner connection; the try bounds it.

A request on the inner connection must carry the pass of this very try. Any other token, or none, is refused
before anything else happens:

| Door | Refusal |
|---|---|
| REST | 403 `FORBIDDEN` |
| the four entity and search RPCs | that RPC's error envelope with `FORBIDDEN` |
| any other RPC | gRPC status `PermissionDenied` |

A callout without a transaction has no pass, so it has no callbacks on the stream; its cnode uses the public
address.

When the try ends, callbacks still open are treated as they are when a dial-in member's callout ends: the
callout's end waits for a joined request in progress, which ends discarded.

## 5. Another try

The owner's loop stays: this node's candidates, then peers, then a wait, then a new pass. An endpoint is one
candidate, tried at most once per pass, in the same round robin as dial-in members. So one
endpoint that is down does not use up a callout's tries by itself: peers are asked before it is tried again. As
with a dial-in member, a failed try costs a try, so with `retryPolicy: NONE` no peer is asked after it.

An endpoint stands for many instances, so a further pass may help. After a pass that tried an endpoint, when the
failure allows another try, tries are left and the `ready` budget is not used up, the loop pauses and makes a new
pass. The pause is 250 ms, then 500 ms, then 1 s, then 2 s each time. It does not use the patience
(`CYODA_DISPATCH_WAIT_TIMEOUT`), which stays the wait for a member that does not exist.

**Time.** When an endpoint matches the callout, its deadline is

    tries × answer limit + patience + hand-over allowance + ready budget + sum of the possible pauses

and unchanged otherwise. One function computes it, for the loop and for `schedulerCalloutDeadlineMax`. With all
defaults at the upper bound the longest callout grows from 275 s to 296.75 s, still under PostgreSQL's 5 minutes
of idle time in a transaction; the documents that state 275 s state both.

## 6. The pnode proves who it is

A cnode that takes work from anyone runs forged work, and a sidecar would send its bearer token to the caller,
inside a callback. So the pnode sends a callout token in the metadata key `cyoda-callout-token`: a JWT signed
with the node's current signing key (RS256), header `typ: callout+jwt`, claims `iss`, `aud` (the endpoint's
URL), `tenant`, `iat`, `exp` (the `ready` budget plus the pass allowance) and `jti`. It names no user and has no
`caas_org_id`, so every API door refuses it.

The cnode verifies signature, `typ`, `aud`, `tenant` and time against the keys at
`<cyoda URL>/.well-known/jwks.json`, reads the keys again (rate-limited) when it meets an unknown key id, and
refuses the stream with `Unauthenticated` when a check fails and `Unavailable` when it cannot get the keys.

In mock IAM mode there is no signing key, and no token is sent.

## 7. The sidecar

`cyoda sidecar` is a subcommand of the cyoda binary, in the same image.

**The callout door** serves `CalloutService` over plaintext HTTP/2; the platform ends TLS.

**To the application** the sidecar sends each callout as an HTTP POST in the CloudEvents HTTP binding, binary
mode: the attributes as `ce-…` headers (`ce-id`, `ce-type`, `ce-time`, `ce-cyodatxtoken` and the auth context
among them), the event's JSON as the body. The application answers `200`, `Content-Type: application/json`, with
the JSON a dial-in member would send, `requestId` included. The sidecar changes neither body and follows no
redirect. It sends `not_delivered` when it could not connect to the application, for whatever reason, and never
once a byte may have been written.

**The callback door** takes REST and gRPC on one port, HTTP/1.1 and HTTP/2. It is always bound to loopback and
that is not a setting, because whoever reaches it acts as the cnode. Paths are the pnode's own, so an application
only changes the host it calls. The sidecar treats the pass as an opaque key:

| Callback | What the sidecar does | Failure |
|---|---|---|
| pass of an open stream | sends it on that stream | the pnode's own answer |
| pass of no open stream | refuses it; nothing is sent | 410 `CALLOUT_SUPERSEDED`; on the four entity and search RPCs in their envelope; on others `FailedPrecondition` |
| no pass | sends it to the pnode's public address | could not connect: 502 `CALLBACK_FORWARD_FAILED`, retryable, or `Unavailable`; lost later: the same code, not retryable, or `Unknown` |
| pass of an open stream, but the pnode dropped this one callback while the callout goes on | | 502 `CALLBACK_FORWARD_FAILED`, not retryable, or `Unknown` |
| no `Authorization`, and the sidecar's client gets no token | refuses it | 502 `CALLBACK_FORWARD_FAILED`, retryable unless the pnode refused the client |
| an empty pass, more than one, a `CONNECT` or a target that is not a path | refuses it | 400 `BAD_REQUEST`, or `InvalidArgument` |
| `Host` is not `localhost` or a loopback address, or the request comes from a browser (any `Sec-Fetch-Site`, or a foreign `Origin`) | refuses it | 403 `FORBIDDEN`, or `PermissionDenied` |

`CALLBACK_FORWARD_FAILED` is a new error code with its help topic. If a stream breaks under an open callback,
the answer is the 410 of the second row. The sidecar adds its client's bearer token to a request without
`Authorization` and leaves any other as it is, so an application can state a user with an on-behalf-of token.
When the pnode answers 401 to its own token, the sidecar drops the token, and the next callback gets a new one.
The 403 is there because the door lends the cnode's credentials to whoever reaches it: a web page open on the
same machine must not get them.

**Settings**

| Variable | Default | Meaning |
|---|---|---|
| `CYODA_SIDECAR_APP_URL` | required | where callouts are posted, path included |
| `CYODA_SIDECAR_CYODA_URL` | required | the pnode's public address with its context path; WARN for an `http` URL that is not loopback |
| `CYODA_SIDECAR_CYODA_GRPC_URL` | host of `CYODA_SIDECAR_CYODA_URL` | the gRPC address for calls without a pass; WARN for an `http` URL that is not loopback |
| `CYODA_SIDECAR_AUDIENCE` | required with `token` | this cnode's URL as in the operator's list; WARN for an `http` URL that is not loopback |
| `CYODA_SIDECAR_TENANT_ID` | required | the tenant of its client; with the caller check `token` also the only tenant it takes work for, with `none` it takes every tenant's |
| `CYODA_SIDECAR_CLIENT_ID`, `CYODA_SIDECAR_CLIENT_SECRET` (`_FILE`) | unset | its M2M client; both or neither, and neither with the caller check `none` |
| `CYODA_SIDECAR_BIND_ADDRESS`, `CYODA_SIDECAR_PORT` | `127.0.0.1`, `8090` | the callout door |
| `CYODA_SIDECAR_CALLBACK_PORT` | `8091` | the callback door |
| `CYODA_SIDECAR_CALLER_CHECK` | `token` | `none` for a pnode in mock mode; refused together with a client, whose token every caller would get with a callback, as they get everything in it; WARN when not on loopback |

A missing or contradictory setting fails startup.

**Life.** Both ports open at the start. Callbacks are served at once, because an application may need cyoda to
start; a callout waits until the application's port accepts a connection. When a connection is refused later, the sidecar takes no new stream, lets the open ones finish, and exits with an error, so that the platform
replaces the instance. On SIGTERM it does the same and exits with success, within a 10 s limit.

A cnode may implement `CalloutService` itself; the help topic is its contract.

## 8. gRPC on the HTTP port

A Cloud Run service has one port, and a cnode may make gRPC calls outside a transaction.
`CYODA_HTTP_SERVE_GRPC` (default `false`) makes the HTTP port answer gRPC requests as well, over cleartext
HTTP/2, by the same gRPC server and interceptors. The gRPC port stays as it is. The HTTP server's read and write
timeouts do not apply to gRPC requests, which would otherwise cut a member's stream after five minutes. At
shutdown gRPC requests drain as they do on the gRPC port, and the HTTP server's own drain limit is 12 s instead
of 10 s, so that it does not end before them. A new gRPC request is refused `Unavailable` from the start of the
drain, a callback on a callout's stream included. REST callbacks on a callout's stream are served; the HTTP port
itself takes no new connection.

## 9. Documents and chart

- Help: new topics `callout-endpoints` (operator and cnode author) and `cli.sidecar`, and the error topic;
  `config.grpc`, `grpc`, `workflows`, `cluster`, `run`, and the topics of the error codes in §3 where they say
  that a member always dials in or that there is no pause between tries.
- `README.md`, `DefaultConfig()`, `docs/ARCHITECTURE.md` §4.3 and §6, `docs/cloud-parity/callout-endpoints.md`.
- `docs/google-cloud-run.md`, the handbook: setup, secrets, pnode always on or asleep (schedules that must fire
  on time need it on), sizing, cost, upgrades, long background work in an application, troubleshooting. Its
  commands are run on Cloud Run by the project lead before release. Infrastructure code is not in this repository.
- Helm chart: a value for extra volumes, so that the list can be mounted; `COMPATIBILITY.md` with it.

## 10. Tests

e2e runs on PostgreSQL with a real sidecar and a small HTTP application. "gRPC" means a gRPC client: in
`internal/grpc`, or in the package a row names. A "unit" test runs real servers where a row says so.

| Scenario | unit | e2e | parity | gRPC |
|---|---|---|---|---|
| processor, criterion, schedule function through an endpoint | | x | x | |
| REST and gRPC callback: joined, undone when the callout fails, 410 when late | | x | x | |
| each row of §3's failure table: kind, code, status, retryable | x | x | | x |
| Google login refused (the metadata server's address is no setting) | x | | | |
| `NoHandOffProof` for `not_delivered`; a scheduled run that never ran | x | x | | |
| a processor that is not `idempotent`: retried before the hand-off, not after | | x | x | |
| ready budget apart from the answer limit | x | x | | |
| deadline formula | x | | | |
| endpoint down, dial-in member on a peer answers, with tries to spare; `NONE` asks no peer | x | x (cluster) | | |
| at startup, a due scheduled run waits for the doors | x | | | |
| peer running a hand-over does not use its endpoints | x | x (cluster) | | |
| endpoint recovers | x | x | | |
| pauses; more streams than one connection takes | x | | | |
| tenant A's endpoint never gets tenant B's work | x | x | | |
| callout token: another audience, another tenant | x | x | | x (`internal/sidecar`) |
| callout token: each other wrong claim | x | | | |
| callout token: unknown key id, keys unavailable | x | | | x (`internal/sidecar`) |
| callout token refused at the HTTP and gRPC API doors | | x | | x |
| inner connection: another pass, no pass, on each door | | x | | x |
| inner connection: slow reader beside a fast call, cancellation, 10 MiB bodies | x | x | | |
| sidecar: each row of its callback table, own `Authorization`, redirect | x | x | | |
| sidecar: application gone, stop with work open | x | x | | |
| sidecar: SIGTERM, startup refusals (`cmd/cyoda`, `internal/sidecar`) | x | | | |
| list: each startup refusal | x | | | |
| gRPC on the HTTP port: on (unit: `cmd/cyoda`, real servers) | x | x | | |
| gRPC on the HTTP port: off, a stream longer than the read timeout (`cmd/cyoda`, real servers) | x | | | |
| application answer without or with a wrong `requestId` | x | x | | |

Not provable here, checked by hand on Cloud Run before release: `ready` before `work` through Google's proxy,
Google login, a pnode rollout with callouts open, a cold start.

## 11. Left to the builder

Package layout; frame field names and reason codes; how endpoints and dial-in members share the candidate
interface (endpoints are keyed by tenant and name, since a name alone is not unique); how connections are pooled.
