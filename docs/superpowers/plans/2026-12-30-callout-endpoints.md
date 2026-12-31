# Callouts to configured endpoints, and the sidecar — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A pnode calls cnodes at addresses from an operator's list, callbacks return on the same stream, and a sidecar lets a plain web service be such a cnode.

**Architecture:** The owner's loop treats an endpoint as one more candidate per pass. A try is one gRPC stream: `ready`, `work`, `answer`, and an ordinary HTTP/2 connection for callbacks inside `tunnel` frames, served in process by the existing HTTP handler and gRPC server. `cyoda sidecar` is the other end of the stream and speaks HTTP to the application.

**Tech Stack:** Go 1.27.5, grpc-go 1.85, `net/http` (HTTP/2 over cleartext, `Transport.NewClientConn`), buf, yaml.v3, testcontainers-go, Helm.

**Spec:** `docs/superpowers/specs/2026-12-30-callout-endpoints-design.md`. Read all of it before any task; "§n" refers to it.

## Global Constraints

- Work in this worktree, branch `feat/callout-endpoints`. The branch `spike/callout-stream` is throwaway: look at `spike/ready/tunnel_test.go` for the HTTP/2-in-a-stream technique, copy no code from it.
- With no list configured, nothing changes: no new goroutine, connection, log line or time limit.
- Workflow definitions, the SPI and the storage plugins do not change.
- Defaults: `CYODA_CALLOUT_READY_TIMEOUT_MS` 20000, `CYODA_HTTP_SERVE_GRPC` false, sidecar port 8090, callback port 8091. Pauses 250 ms, 500 ms, 1 s, then 2 s. `work` and `answer` at most 16 MiB.
- Metadata keys: `cyoda-callout-token`, `x-serverless-authorization`.
- No token, pass, secret or `Authorization` value in any log line or error. Client text names an endpoint by `name`, never by URL.
- Every real-time read carries `// realtime: <reason>`.
- `log/slog` only. No issue numbers, history or user names in code, comments, errors, help or documents.
- Commit after each green step group. Messages end with `Co-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>`.

## Test-running policy

| Tier | Command | When |
|---|---|---|
| T0 | `go test ./<package> -run '^(TestA\|TestB)$'` | RED and GREEN of each step |
| T1 | `go test ./<package>/...` for the packages the task touched | end of each task |
| T2 | `go test -timeout 30m ./internal/e2e -run '<names>'`; `go test -count=1 ./e2e/parity/{memory,sqlite,postgres} -run '<names>'` | Tasks 12 to 14, the named tests only |
| T3 | `make test`, `go vet ./...` | once, before the PR |
| T4 | CI on the PR | the full suite; never `make test-full` or `make race` locally |

Write full output to a file in the scratchpad and read that. A selector that matches nothing prints `[no tests to run]`: check that the named tests ran. Reviewers run no suites, no servers and no command from a document. Concurrency-heavy tasks (2, 5, 6, 7, 9) also run T0 once with `-race`.

## Review Focus

1. **An application that closes idle connections** — a callout never goes out on a stale pooled connection and is never reported as lost because of one. Task 8, `TestApp_NoReuseOfClosedConnection`.
2. **A callback that itself starts a callout to the same endpoint** — it gets its own stream and both finish. Task 13, `TestEndpointCallout_NestedCallout`.
3. **A trailing slash or a default port in the operator's URL or the sidecar's audience** — refused at startup with a message naming the problem, never a mismatch at the first callout. Tasks 1 and 10, the URL rows.
4. **An answer sent while a callback is still open** — the answer ends the try at once; the callback is discarded and answered 410. Task 13, `TestEndpointCallout_AnswerBeforeCallbackEnds`.
5. **A user id or name outside ASCII in the auth context** — reaches the application intact through the `ce-` headers (percent-encoded as the CloudEvents HTTP binding says). Task 8, `TestApp_RequestHeaders`.

## File structure

| File | Responsibility |
|---|---|
| `internal/callout/endpoint/list.go` | parse and validate the operator's list; `ParseURL` shared with the sidecar |
| `internal/callout/endpoint/{client,conn,google}.go` | open a stream, run one try, connections, Google login |
| `internal/calloutstream/conn.go` | a `net.Conn` over `tunnel` frames, used by both ends |
| `proto/cyoda/callout-service.proto` | the wire |
| `internal/auth/callout_token.go`, `remote_keys.go` | mint and verify the callout token; keys from a JWKS URL |
| `internal/grpc/candidate.go`, `run_owner.go`, `answer.go` | candidates, the owner's local pass, answer reading shared by both transports |
| `internal/grpc/callback_door.go`, `over_http.go`, `refusal.go` | serve the inner connection; gRPC over an HTTP handler; one refusal on every door |
| `internal/callout/{coordinator,timing}.go` | passes, pauses, the one deadline formula |
| `internal/sidecar/*.go`, `cmd/cyoda/sidecar.go` | the sidecar and its command |

## Order

1, 2 and 3 are independent. 4 → 5. 6 needs 1, 2, 3, 4. 7 needs 2. 8 needs 2, 3. 9 needs 7, 8. 10 needs 9. 11 needs 5, 6, 7. 12 needs 7. 13 needs 10, 11, 12. 14 to 16 need 13. Tests are green after every task.

---

### Task 1: The operator's list and the settings

**Files:** Create `internal/callout/endpoint/list.go`, `list_test.go`. Modify `app/config.go` (`CalloutConfig`, `DefaultConfig`, `ValidateCallout`, `HTTPConfig`), `app/config_test.go`.

**Interfaces — Produces:**
- `type Entry struct { Name string; Tenant spi.TenantID; Tags []string; URL string; Login string }`; `const LoginGoogle = "google"; const LoginNone = "none"`
- `func Load(path string) ([]Entry, error)`
- `func ParseURL(s string) (*url.URL, error)` — the rules of §2, and: a default port written out is refused
- `CalloutConfig.EndpointsFile string` (`CYODA_CALLOUT_ENDPOINTS_FILE`), `CalloutConfig.ReadyTimeout time.Duration` (`CYODA_CALLOUT_READY_TIMEOUT_MS`), `HTTPConfig.ServeGRPC bool` (`CYODA_HTTP_SERVE_GRPC`)

- [ ] **Step 1: Failing tests.** `TestLoad_Valid`: the example of §2 gives that `Entry`. `TestLoad_Refuses`: one row per refusal in §2, plus an empty `endpoints`, a second YAML document, a duplicate tag; each asserts that the error names the entry (by name or index) and the key. `TestParseURL`: accepts `https://a.example.com`, `http://127.0.0.1:8090`; refuses `https://a.example.com/`, `https://a.example.com:443`, `https://u:p@a.example.com`, `ftp://a`, `https://A.example.com` (upper case), a query, a fragment; the error for the trailing slash says to remove it, and no error repeats a URL's user part. `TestValidateCallout_ReadyTimeout`: 0 refused.
- [ ] **Step 2:** T0, expect FAIL (undefined).
- [ ] **Step 3:** Implement with `yaml.Decoder.KnownFields(true)`. Tenant ids go through the existing tenant id check (`common.ValidateTenantID` or the check `buildUserContext` calls for `caas_org_id`; use the same function).
- [ ] **Step 4:** T1 on both packages, PASS. Commit `feat(callout): the operator's list of compute-node endpoints`.

### Task 2: The wire, and a connection inside a stream

**Files:** Create `proto/cyoda/callout-service.proto`, generated files under `api/grpc/cyoda/`, `internal/calloutstream/conn.go`, `conn_test.go`. Modify `proto/embed.go` if it lists files.

**Interfaces — Produces:**

```proto
service CalloutService {
  rpc callout(stream CalloutFrame) returns (stream CalloutFrame);
}
message CalloutFrame {
  oneof frame {
    Ready ready = 1;
    io.cloudevents.v1.CloudEvent work = 2;
    io.cloudevents.v1.CloudEvent answer = 3;
    NotDelivered not_delivered = 4;
    AppFailed app_failed = 5;
    bytes tunnel = 6;
  }
}
message Ready {}
message NotDelivered {}
message AppFailed {
  enum Reason { REASON_UNSPECIFIED = 0; STATUS = 1; CONNECTION_LOST = 2; NOT_JSON = 3; TOO_LARGE = 4; }
  Reason reason = 1;
  int32 status = 2; // the application's HTTP status, for STATUS
}
```

- `func calloutstream.New(send func(p []byte) error) *Conn` — a `net.Conn`; `Write` sends frames of at most 32 KiB; `func (c *Conn) Feed(p []byte) error` hands received bytes to `Read`, blocking when 1 MiB is unread; `Close` unblocks everything. Same `package` and `go_package` as `cyoda-cloud-api.proto`.

- [ ] **Step 1: Failing tests** in `conn_test.go`, over a real gRPC stream of the new service on a loopback listener, HTTP/2 client on the server side and HTTP/2 server on the client side: `TestConn_SlowReaderDoesNotHoldUpAnother` (1 MiB response unread; a second request answers within 2 s), `TestConn_TenMiBBothWays` (bytes equal), `TestConn_CancelReachesTheHandler`, `TestConn_GRPCThroughIt` (health `Check`: `SERVING`, and an unknown service keeps `NotFound`), `TestConn_CloseUnblocksReadWriteFeed`, `TestConn_Deadlines`.
- [ ] **Step 2:** `cd proto && buf lint && buf generate`; check that the existing generated files do not change (`git diff --stat api/grpc`). T0, expect FAIL.
- [ ] **Step 3:** Implement `Conn`. An unbuffered pipe deadlocks when both ends send their HTTP/2 greeting first, hence the buffer.
- [ ] **Step 4:** T0 with `-race`, PASS. Commit `feat(grpc): CalloutService and a connection inside its stream`.

### Task 3: The callout token

**Files:** Create `internal/auth/callout_token.go`, `callout_token_test.go`, `remote_keys.go`, `remote_keys_test.go`. Modify `internal/auth/jwt.go` (header type as a parameter of an unexported `sign`; `Sign` unchanged for callers).

**Interfaces — Produces:**
- `type CalloutTokenRequest struct { Issuer, Audience string; Tenant spi.TenantID; TTL time.Duration }`
- `func MintCalloutToken(ctx context.Context, keys KeyStore, req CalloutTokenRequest) (string, error)`
- `func VerifyCalloutToken(tok string, keys KeySource, audience string, tenant spi.TenantID) error`; `var ErrKeysUnavailable`
- `func NewRemoteKeySource(jwksURL string, client *http.Client) *RemoteKeySource` — a `KeySource`; reads on first use and on an unknown `kid`, at most once a second; a failed read is `ErrKeysUnavailable`; a key the server stopped publishing stops verifying within 5 minutes

- [ ] **Step 1: Failing tests.** `TestCalloutToken_RoundTrip` (header `typ` is `callout+jwt`; claims exactly `iss aud tenant iat exp jti`). `TestVerifyCalloutToken_Refuses`, rows: wrong audience, `aud` as an array, wrong tenant, no tenant, expired, issued in the future, `typ: JWT`, no `typ`, `alg: none`, another key, unknown `kid`, an ordinary client token. `TestJWKSValidator_RefusesCalloutToken` (with and without an expected audience equal to the token's). `TestRemoteKeySource_*`: new key found on an unknown `kid`; 100 unknown kids cause one read within a second; server down gives `ErrKeysUnavailable`; a withdrawn key.
- [ ] **Step 2–3:** T0 FAIL; implement; T0 PASS.
- [ ] **Step 4:** T1, commit `feat(auth): callout token and remote keys`.

### Task 4: Endpoints as candidates of the owner's local pass

**Files:** Create `internal/grpc/candidate.go`, `run_owner.go`, `answer.go`, `run_owner_test.go`. Modify `run_local.go`, `dispatch.go`, `streaming.go`, `selector.go`, `members.go`.

**Interfaces — Produces** (package `internalgrpc`):
- `type Candidate interface { CandidateID() string; pick() *uint64 }`, implemented by `*Member` and `*Endpoint`; `MemberSelector.Select([]Candidate) Candidate`
- `type Endpoint struct { Name string; TenantID spi.TenantID; Tags []string; URL string; Login string; … }`
- `type EndpointDialer interface { Open(ctx context.Context, ep *Endpoint) (EndpointStream, error) }` — returns when `ready` has arrived; `ctx` is bounded by the ready budget
- `type EndpointStream interface { Deliver(ctx context.Context, ce *cepb.CloudEvent, pass string) Delivery; Close() }`
- `type Delivery struct { Answer *cepb.CloudEvent; NotDelivered, AppFailed, Lost, SawCallback bool; Status int; Reason cyodapb.AppFailed_Reason }`
- `type ReadyBudget struct{…}`; `func NewReadyBudget(d time.Duration) *ReadyBudget`; `func (b *ReadyBudget) Left() time.Duration`
- `func (d *ProcessorDispatcher) UseEndpoints(eps []*Endpoint, dialer EndpointDialer)`; `func (d *ProcessorDispatcher) HasEndpoint(tenant spi.TenantID, tagsCSV string) bool`
- `func (d *ProcessorDispatcher) RunOwner(ctx context.Context, call Callout, maxTries int, ready *ReadyBudget) LocalResult`; `LocalResult.TriedEndpoint bool`. `RunLocal` keeps its signature and never uses endpoints: it is what a peer runs.
- `func parseAnswer(eventType string, payload json.RawMessage) (requestID string, resp *ProcessingResponse)`; `func (d *ProcessorDispatcher) readAnswer(ctx context.Context, call Callout, resp *ProcessingResponse, id string) (CalloutResult, *contract.CalloutFailure)`

- [ ] **Step 1: Refactor under the existing tests.** Extract `parseAnswer` from the three `handle…Response` functions and `readAnswer` from `dispatchCalloutToMember`; introduce `Candidate`. No behaviour change: T1 on `internal/grpc`, `internal/callout`, `internal/cluster/dispatch`, PASS. Commit.
- [ ] **Step 2: Failing tests** with a scripted `EndpointDialer`:
  - `TestRunOwner_FailureTable`: every row of the §3 table; asserts kind, code, HTTP status, retryable, `HandedOff`, and that no message holds the URL.
  - `TestRunOwner_EndpointOncePerPass`; `TestRunOwner_RoundRobinWithMembers`; `TestRunOwner_OtherTenantNeverCandidate`; `TestRunOwner_NoTagsMatchesEveryEndpointOfTheTenant`.
  - `TestRunOwner_PassMintedAfterReady`: `ready` after 80 ms; the pass's expiry counts from the hand-off, and the answer limit starts there too.
  - `TestRunOwner_ReadyBudgetIsShared`: two endpoints, budget 100 ms, the first uses it all; the second is not opened.
  - `TestRunOwner_AnswerWithWrongOrNoRequestID`: Terminal at once.
  - `TestRunLocal_NeverUsesEndpoints`.
- [ ] **Step 3:** T0 FAIL; implement; T0 PASS.
- [ ] **Step 4:** T1 on the three packages. Commit `feat(callout): endpoints are candidates of the owner's pass`.

### Task 5: Passes, pauses and the deadline

**Files:** Create `internal/callout/timing.go`, `timing_test.go`, `endpoint_pass_test.go`. Modify `coordinator.go`, `app/app.go` (`schedulerCalloutDeadlineMax`), `app` test of it.

**Interfaces:**
- Consumes: Task 4's `RunOwner`, `HasEndpoint`, `ReadyBudget`, `LocalResult.TriedEndpoint`.
- Produces: `Config.ReadyTimeout time.Duration`; `func pauseBefore(retry int) time.Duration`; `func MaxDuration(tries int, answerLimit, patience, handover, ready time.Duration, endpoints bool) time.Duration`

- [ ] **Step 1: Failing tests.** `TestMaxDuration`: 4 tries, 60 s, 5 s, 30 s, 20 s gives 275 s without and 296.75 s with endpoints. `TestPauseBefore`: 250 ms, 500 ms, 1 s, 2 s, 2 s. In `endpoint_pass_test.go`, with a scripted dialer and a fake `PeerRouter`:
  - `TestLoop_PeerAskedBeforeEndpointIsRetried`: endpoint down, peer answers; one endpoint try, no pause.
  - `TestLoop_NoneAsksNoPeerAfterAFailedTry`.
  - `TestLoop_EndpointRetriedAfterPauses`: fails three times without hand-off, then answers; success for a processor that is not repeat-safe; gaps at least 250 ms, 500 ms, 1 s; four fencing numbers, each higher.
  - `TestLoop_PauseDoesNotUsePatience`: patience 0 still retries.
  - `TestLoop_NoAnswerNotRepeatSafeStops`; `TestLoop_BudgetUsedUpStops`; `TestLoop_CallerGoneDuringPause`; `TestLoop_NotDeliveredCarriesNoHandOffProof`.
  - `TestLoop_WithoutEndpointsUnchanged`: deadline and passes as before.
- [ ] **Step 2–3:** T0 FAIL; implement (`loop` calls `RunOwner`; the pause is not cut short by a member change); T0 PASS, then once with `-race`.
- [ ] **Step 4:** `schedulerCalloutDeadlineMax` calls `MaxDuration`. T1. Commit `feat(callout): pauses and new passes for endpoints`.

### Task 6: The endpoint client

**Files:** Create `internal/callout/endpoint/client.go`, `conn.go`, `google.go` and tests.

**Interfaces:**
- Consumes: Tasks 1 to 4.
- Produces: `type Options struct { Token func(ctx context.Context, aud string, tenant spi.TenantID) (string, error); Callbacks func(conn net.Conn, pass string) (stop func()) }` (`Token` nil in mock mode); `func NewClient(o Options) *Client`, an `internalgrpc.EndpointDialer`; `func (c *Client) Close() error`

- [ ] **Step 1: Failing tests** against an in-process `CalloutService`:
  - `TestOpen_*`: metadata carries the callout token; no token in mock mode; `Unauthenticated`, a refused connection and a bad TLS certificate each fail well before the budget ends; `ready` never sent ends with the context.
  - `TestOpen_RetryDialsAfresh`: server down for one try, up for the next 250 ms later; the second succeeds.
  - `TestOpen_MoreStreamsThanOneConnectionTakes`: server allows 2 streams per connection; 5 streams are ready at the same time.
  - `TestDeliver_*`: each frame gives its `Delivery`; an unknown or out-of-order frame is `Lost`; a 16 MiB `work` passes; an answer over the limit is a readable failure, not `Lost`.
  - `TestDeliver_CancelReachesTheCnode`; `TestDeliver_CallbackServedOnTheStream` (`SawCallback` true); `TestClient_IdleSendsNothing`: no frame from the client in 2 s of idleness.
  - `TestGoogleLogin_*`: fake metadata server; header `Metadata-Flavor: Google`; audience is the URL; cached until 5 minutes before expiry; a failure is an `Open` error.
  - `TestClient_LogsNameAndCauseOnly`: ERROR line has tenant and name, no token.
- [ ] **Step 2–3:** T0 FAIL; implement; T0 PASS with `-race`. `ClientConn.ResetConnectBackoff` alone does not give a fresh attempt within the same call; the retry test decides.
- [ ] **Step 4:** T1. Commit `feat(callout): client for compute-node endpoints`.

### Task 7: The callback door

**Files:** Create `internal/grpc/callback_door.go`, `over_http.go`, `refusal.go` and tests.

**Interfaces — Produces:**
- `func GRPCOverHTTP(s *googlegrpc.Server) (h http.Handler, close func())` — forwards HTTP/2 gRPC requests to `s` over an in-memory listener with a buffer; keeps trailers, streaming and cancellation; clears the request's read and write deadlines
- `func IsGRPC(r *http.Request) bool` — HTTP/2 and `content-type: application/grpc…`
- `func WriteRefusal(w http.ResponseWriter, r *http.Request, appErr *common.AppError, code codes.Code)` — REST problem; the RPC's own error envelope for the four entity and search RPCs; status `code` for any other
- `func NewCallbackDoor(rest, grpc http.Handler) *CallbackDoor`; `func (d *CallbackDoor) Serve(conn net.Conn, pass string) (stop func())`

- [ ] **Step 1: Failing tests.** `TestCallbackDoor_PassMustBeThisTrys`: another pass, no pass, two pass headers; on REST, each of the four RPCs, and `entityModelManage`; asserts 403 `FORBIDDEN`, envelope `FORBIDDEN`, `PermissionDenied`, and that neither handler ran. `TestCallbackDoor_REST` and `_GRPCUnaryAndStream` pass through. `TestGRPCOverHTTP_DrainsOnGracefulStop`: a call in progress finishes. `TestWriteRefusal_EnvelopeIsSchemaValid`. The comparison is constant-time.
- [ ] **Step 2–3:** T0 FAIL; implement; T0 PASS with `-race`.
- [ ] **Step 4:** T1. Commit `feat(grpc): serve callbacks on a callout's own stream`.

### Task 8: Sidecar, callout side

**Files:** Create `internal/sidecar/callouts.go`, `app.go` and tests.

**Interfaces:**
- Consumes: Tasks 2, 3.
- Produces: `type Application struct{…}`; `func NewApplication(url string) *Application`; `func (a *Application) Post(ctx context.Context, ce *cepb.CloudEvent) *cyodapb.CalloutFrame`; `type Streams struct{…}` with `add(pass string, inner *http.ClientConn) (remove func())` and `find(pass string) (*http.ClientConn, bool)`; `type Callouts struct{…}`, the `CalloutServiceServer`, with `Drain()`

- [ ] **Step 1: Failing tests.**
  - `TestApp_RequestHeaders`: POST, body byte for byte, `Content-Type: application/json`, `ce-id`, `ce-type`, `ce-source`, `ce-specversion`, `ce-time` (RFC 3339), `ce-cyodatxtoken`, the auth context attributes, and a user id `Zoë` percent-encoded.
  - `TestApp_Outcomes`: 200 with JSON gives `answer` with the type that belongs to the request type and the body unchanged; 200 with HTML or no body `NOT_JSON`; 204, 404 and 307 (not followed) `STATUS`; 500 `STATUS`; over 16 MiB `TOO_LARGE`; refused connection `not_delivered`; connection closed after the request `CONNECTION_LOST`.
  - `TestApp_NoReuseOfClosedConnection`: the server closes each connection after its answer without saying so; 50 posts in a row all answer.
  - `TestCallouts_Order`: `ready` first; `work` twice ends the stream. `TestCallouts_CancelReachesTheApplication`.
  - `TestCallouts_CallerCheck`: bad token `Unauthenticated`, keys unavailable `Unavailable`, `none` accepts.
- [ ] **Step 2–3:** T0 FAIL; implement (no keep-alive to the application); T0 PASS with `-race`.
- [ ] **Step 4:** T1. Commit `feat(sidecar): callouts to a plain web service`.

### Task 9: Sidecar, callback side, and the new error code

**Files:** Create `internal/sidecar/callbacks.go`, `client_token.go` and tests, `cmd/cyoda/help/content/errors/CALLBACK_FORWARD_FAILED.md`. Modify `internal/common/error_codes.go`. The entity error matrix stays as it is: only the sidecar answers with this code.

**Interfaces:**
- Consumes: `Streams` (Task 8), `WriteRefusal`, `IsGRPC` (Task 7).
- Produces: `func NewCallbacks(o CallbackOptions) http.Handler`; `type CallbackOptions struct { Streams *Streams; CyodaURL, GRPCURL *url.URL; Bearer func(context.Context) (string, error) }`; `ErrCodeCallbackForwardFailed = "CALLBACK_FORWARD_FAILED"`

- [ ] **Step 1: Failing tests.** `TestCallbacks_Table`: each row of the §7 callback table × REST, an entity RPC, `entityModelManage`; asserts status, code, retryable, and for the 410 that nothing was sent. `TestCallbacks_StreamBreaksUnderACallback` (410). `TestCallbacks_Bearer`: added when absent, kept when present, on REST and gRPC; two pass headers refused. `TestCallbacks_PathsUnchanged` (`/api/entity/…?x=1`). `TestClientToken_*`: `POST <cyoda URL>/tenants/{tenant}/oauth/token`, renewed before expiry, one request for concurrent callers, failure is `CALLBACK_FORWARD_FAILED` and logs no secret.
- [ ] **Step 2–3:** T0 FAIL; implement; T0 PASS with `-race`. `TestErrCode_Parity` passes with the help topic.
- [ ] **Step 4:** T1. Commit `feat(sidecar): callbacks over REST and gRPC`.

### Task 10: The `cyoda sidecar` command and its life

**Files:** Create `internal/sidecar/config.go`, `sidecar.go` and tests, `cmd/cyoda/sidecar.go`, `sidecar_test.go`, `cmd/cyoda/help/content/cli/sidecar.md`. Modify `cmd/cyoda/commands.go`, `cli.md`.

**Interfaces — Produces:** `func ConfigFromEnv() (Config, error)`; `func New(cfg Config) (*Sidecar, error)`; `func (s *Sidecar) Run(ctx context.Context, callouts, callbacks net.Listener) error` — nil after `ctx` ends and the drain is done, an error when the application is gone. Tests in other packages run the sidecar in process through these.

- [ ] **Step 1: Failing tests.** `TestConfigFromEnv`: defaults of the §7 table; refusals: each required one missing, id without secret, unknown caller check, audience that `endpoint.ParseURL` refuses, equal ports. `TestRun_*`: no stream accepted before the application listens; application gone: open stream finishes, new ones refused, error returned; `ctx` ended: open stream finishes, nil; drain stops at 10 s; WARN for `none` off loopback; the callback listener is loopback whatever the bind address. In `cmd/cyoda`: the subcommand runs, SIGTERM exits 0, a missing setting exits non-zero with its name.
- [ ] **Step 2–3:** T0 FAIL; implement; T0 PASS.
- [ ] **Step 4:** T1. Commit `feat(cli): cyoda sidecar`.

### Task 11: Wire it into the server

**Files:** Modify `app/app.go`, `app/app_test.go` or a new `app/endpoints_test.go`.

**Interfaces — Consumes:** `endpoint.Load`, `endpoint.NewClient`, `UseEndpoints`, `NewCallbackDoor`, `GRPCOverHTTP`, `MintCalloutToken`.

- [ ] **Step 1: Failing tests.** `TestApp_SchedulerStartsAfterTheDoors`: a due scheduled run at startup finds its callback door. `TestApp_EndpointsFileRefusedStopsStartup` (subprocess, as the existing startup-failure tests). `TestApp_WarnsForPlainHTTPEndpoint`: WARN with the name; none for loopback. `TestApp_EndpointTagsAreNotAdvertised`.
- [ ] **Step 2–3:** T0 FAIL; implement: after the gRPC server exists, build the door, the client and `UseEndpoints`, then start the scheduler. Token TTL is the ready budget plus the pass allowance. `Close` closes the client after the servers have drained. T0 PASS.
- [ ] **Step 4:** T1 on `app`, `cmd/cyoda`. Commit `feat(app): call compute nodes at configured endpoints`.

### Task 12: gRPC on the HTTP port

**Files:** Modify `app/app.go` (`Handler`), `cmd/cyoda/httpserver.go`, `run.go`; tests beside them; e2e `internal/e2e/grpc_on_http_port_test.go`.

- [ ] **Step 1: Failing tests.** `TestHTTPServer_ServesGRPC`: off, a gRPC call fails; on, `Check`, `entityManage` and `startStreaming` work, REST over HTTP/1.1 still works, a missing token is `Unauthenticated`. `TestHTTPServer_StreamOutlivesTheReadTimeout`: read timeout 200 ms, a member stream still serves a callout after 1 s. e2e `TestGRPCOnHTTPPort`: a member joined on the HTTP port runs a processor with a joined gRPC callback.
- [ ] **Step 2–3:** T0 FAIL; implement: `Protocols` with HTTP/1 and unencrypted HTTP/2 only when the setting is on; T0 PASS.
- [ ] **Step 4:** T1, and T2 for the e2e test. Commit `feat(http): serve gRPC on the HTTP port when asked`.

### Task 13: End-to-end coverage

**Files:** Create `internal/e2e/endpoint_harness_test.go`, `endpoint_callout_test.go`, `endpoint_callback_test.go`, `endpoint_failure_test.go`, `endpoint_cluster_test.go`, `internal/grpc/endpoint_rpc_test.go`.

**Interfaces — Produces:** `func newEndpointHarness(t *testing.T, configure func(*app.Config), app http.Handler) *endpointHarness` — a `callbackHarness` with one endpoint, an in-process sidecar and the application; `callbackBase string`, `callbackGRPC *grpc.ClientConn` for the application's callbacks. The sidecar's listeners are bound first, so that the list can name them.

- [ ] **Step 1: Write the tests**, each through a real sidecar on PostgreSQL:
  - Callouts: `TestEndpointCallout_ProcessorCriterionFunction`; `_NoRequestID`; `_AnswerBeforeCallbackEnds`; `_NestedCallout`; `_ClientGoesAway` (the application's request is cancelled, nothing is kept).
  - Callbacks, REST and gRPC in one table: `TestEndpointCallback_JoinedAndCommitted`, `_UndoneWhenTheCalloutFails`, `_LateIs410`, `_OutsideTheTransaction` (survives a failed operation), `_TenMiB`, `_AuditNamesTheClient`; `TestEndpointTunnel_ForeignPass` with a hand-written cnode.
  - Failures: `TestEndpointFailure_Table`: every row of §3 with the status, code and `retryable` a client sees, no URL in any body, and nothing stored; `TestEndpointFailure_RetriedOnlyBeforeHandOff`; `_ScheduledRunThatNeverRan` stays runnable; `_EndpointRecovers`.
  - Tenants and tokens: `TestEndpoint_OtherTenantNeverServed`; `TestEndpoint_CalloutTokenRefusedByTheAPI` (HTTP and gRPC).
  - Beside others: `TestEndpoint_BesideDialInMember`; `TestEndpointMN_PeerMemberServesWhenEndpointIsDown`, and with `NONE` the peer gets nothing.
  - gRPC envelope: `internal/grpc/endpoint_rpc_test.go`, one test per kind of §3, asserting `Success` and `Error.Code` of an `entityManage` answer.
- [ ] **Step 2:** For each group, break the code it covers once (for example answer the foreign pass, or keep the answer limit running before `ready`) and see the test fail; then restore. Note each in the commit body.
- [ ] **Step 3:** T2 for these tests, PASS. Commit `test(e2e): callouts to endpoints`.

### Task 14: Cross-backend parity

**Files:** Create `e2e/parity/endpoint_callout.go`. Modify `e2e/parity/registry.go`, `registry_count_test.go` (309 to 312).

- [ ] **Step 1:** Scenarios `RunEndpointCalloutKinds` (processor, criterion, schedule function), `RunEndpointCallbacks` (REST and gRPC, joined, undone, late 410), `RunEndpointRetryRule` (not `idempotent`: retried before the hand-off, not after). Each mints its tenant on the fixture, binds the sidecar's listeners, writes the list to `t.TempDir()`, starts `NewFreshStack` with `CYODA_CALLOUT_ENDPOINTS_FILE`, and runs `internal/sidecar` in process. A fixture without `FreshStackFixture` skips.
- [ ] **Step 2:** T2 on memory, sqlite and postgres, PASS. Commit `test(parity): endpoint callouts`.

### Task 15: Documents and chart

**Files:** §9's list: help `callout-endpoints.md` (new), `config/grpc.md`, `grpc.md`, `workflows.md`, `cluster.md`, `run.md`, `auth/clients.md`, `errors/{COMPUTE_MEMBER_DISCONNECTED,DISPATCH_TIMEOUT,CALLOUT_FAILED,NO_COMPUTE_MEMBER_FOR_TAG,CALLOUT_SUPERSEDED}.md`; `README.md`; `docs/ARCHITECTURE.md` §3.4 (the 275 s passage), §4.3, §6; `docs/cloud-parity/callout-endpoints.md`; `CHANGELOG.md`; `deploy/helm/cyoda` (`extraVolumes`, `extraVolumeMounts` in values, schema, StatefulSet, README, chart version); `COMPATIBILITY.md`.

- [ ] **Step 1:** Write them. `callout-endpoints.md` holds the whole contract for a cnode author: headers, body, answers and statuses, callbacks, tokens to verify, frames for those who skip the sidecar, and a complete example in Node.js without libraries.
- [ ] **Step 2:** `grep -rnE '275 ?s|no pause between|always dials|must dial' docs cmd/cyoda/help README.md`: every hit is right or changed. Chart test: a render with a volume mounts it, one without is unchanged.
- [ ] **Step 3:** T1 on `cmd/cyoda/help`; `helm lint` and the chart's own tests. Commit `docs: callout endpoints and the sidecar`.

### Task 16: The Google Cloud Run handbook

**Files:** Create `docs/google-cloud-run.md`; link it from `README.md` and `callout-endpoints.md`.

- [ ] **Step 1:** Write the sections of §9, with commands an operator runs in order from an empty project: APIs, service accounts, secrets, database, pnode, first client, cnode with sidecar, a check, an upgrade, removal. State what was measured and what was not. Prices with their date and a link to Google's calculator.
- [ ] **Step 2:** A fresh reader (subagent, no execution) follows it on paper and lists every value or step it does not define. Fix. Commit `docs: running on Google Cloud Run`.

### Task 17: Finish

- [ ] **Step 1:** T3. Exit checks: `git diff origin/release/v0.10.0 | grep -nE '^\+.*#[0-9]{3}'` finds hits only under `docs/superpowers`; every setting of §2, §3, §7, §8 appears in `config.go` or `sidecar/config.go`, in help and in `README.md`; the coverage matrix of §10 has a test name for each cell (list them in the PR body).
- [ ] **Step 2:** Push, open the PR to `release/v0.10.0`, CI green on the head.
- [ ] **Step 3:** `superpowers:requesting-code-review` with a fresh reviewer, then `cyoda-go-security-audit` with another, over the whole PR range on the final head; again after any fix.
- [ ] **Step 4:** Hand the project lead the Cloud Run test with short commands: `ready` before `work`, Google login, both rollouts with callouts open, cold start with the cnode asleep and with both asleep, the handbook's commands. The lead runs every cloud command. Merge waits for it.
