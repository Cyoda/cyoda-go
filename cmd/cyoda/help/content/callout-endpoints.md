---
topic: callout-endpoints
title: "callout-endpoints — compute nodes that cyoda calls"
stability: stable
see_also:
  - cli.sidecar
  - config.grpc
  - grpc
  - workflows
  - auth.clients
  - auth.integration
  - cluster
  - run
  - errors.COMPUTE_MEMBER_DISCONNECTED
  - errors.DISPATCH_TIMEOUT
  - errors.CALLOUT_FAILED
  - errors.CALLOUT_SUPERSEDED
  - errors.CALLBACK_FORWARD_FAILED
  - errors.WORKFLOW_FAILED
---

# callout-endpoints

## NAME

callout-endpoints — compute nodes that cyoda calls at an address, and the contract between them.

## SYNOPSIS

```yaml
# The file named by CYODA_CALLOUT_ENDPOINTS_FILE
endpoints:
  - name: orders
    tenant: acme
    tags: [orders, billing]
    url: https://orders.example.com
    login: none
```

## DESCRIPTION

A workflow gives work to your own code by a **callout**: a processor, a `function` criterion, or the function that times a scheduled transition. The program that does the work is a **compute node**. There are two ways to connect one:

- **It dials in.** The compute node opens the gRPC stream `startStreaming` to cyoda and keeps it open. See `cyoda help grpc`.
- **Cyoda calls it.** The operator of cyoda lists the compute node's address in a file. For each try of a callout cyoda opens one gRPC stream to that address. Such an address is an **endpoint**. The compute node need not run while there is no work, so a platform that starts instances on request can host it. This topic describes this way.

Workflow definitions are the same for both. Cyoda chooses by tenant and `calculationNodesTags`, and one tag may be served by endpoints and by compute nodes that dial in.

A compute node behind an endpoint is made in one of two ways:

- **With the sidecar.** `cyoda sidecar` runs beside your application and turns each callout into an HTTP `POST`. The application is a plain web service in any language. Read CALLOUTS AS HTTP REQUESTS and CALLBACKS below, and `cyoda help cli sidecar` for the settings.
- **Without the sidecar.** The compute node serves the gRPC service `CalloutService` itself. Read WITHOUT THE SIDECAR as well.

A step-by-step guide for Google Cloud Run is in `docs/google-cloud-run.md` of the cyoda-go repository.

## THE LIST OF ENDPOINTS

`CYODA_CALLOUT_ENDPOINTS_FILE` names a YAML file with one list, `endpoints`. Each entry has these five fields. All are required, and no other field is accepted.

- `name` — the name of the endpoint. Clients see it in error messages, in the place of a compute member's id. Two entries of one tenant cannot have the same name.
- `tenant` — the tenant whose callouts the endpoint gets. It gets no callout of another tenant.
- `tags` — a list of at least one tag, none empty or repeated. An endpoint matches a callout by the rule of any compute member: one of its tags is in the callout's `calculationNodesTags`, or the callout names no tags. A tag that contains a comma, or that begins or ends with whitespace, is refused: no `calculationNodesTags` can name it.
- `url` — the address: scheme `http` or `https`, host in lower case, and a port if it is not the scheme's default. A user, a path (also a lone trailing slash), a query, a fragment, and the scheme's default port are refused. With `http`, cyoda speaks HTTP/2 without TLS, and everything on the stream travels unencrypted, access tokens included. Use `http` only on loopback or a network you trust. An `http` address that is not loopback logs a WARN at startup.
- `login` — `none`, or `google` for a Cloud Run service that only authenticated callers may invoke. With `google`, cyoda sends an identity token of Google for the `url` in the metadata `x-serverless-authorization`. It gets the token from the metadata server, so it must itself run on Google Cloud, with a service account that may invoke the service.

The file is read once, when the server starts. A file that is missing, empty or wrong stops the start, and the log names the fault. To change the list, change the file and restart cyoda. In a cluster, give every node the same file: the node that runs an operation calls the endpoints itself and does not ask another node to.

Cyoda connects to an endpoint directly. `HTTP_PROXY` and `HTTPS_PROXY` have no effect.

**The operator decides who gets work.** To stop callouts to an endpoint, remove its entry and restart cyoda. Deleting the compute node's M2M client does not stop them. It stops the compute node's callbacks, once the tokens already issued have expired (`cyoda help auth clients`).

## TRIES AND TIME

An endpoint and a compute member that dialled in are candidates of the same kind, and they take turns. The rules for another try, `retryPolicy` and `idempotent` are those of `cyoda help workflows` (*Tries, waiting and time*). In addition:

- **Ready.** At the start of each try the endpoint says that it is ready, and only then is the work sent. This leaves time for a platform to start an instance. `CYODA_CALLOUT_READY_TIMEOUT_MS` (default 20 seconds) is the time one callout may spend waiting for this, over all its tries. Several endpoints with the same tag share that time: one that accepts the connection and never becomes ready can use all of it, and the endpoints not yet tried are then not tried for that callout. The answer limit (`responseTimeoutMs`) starts when the endpoint is ready.
- **Pauses.** An endpoint can stand for many instances, so one callout may try it more than once. When every candidate has been tried and tries are left, cyoda pauses and starts again. The pauses are 250 ms, 500 ms, 1 s, and then 2 s each.
- **Each failed try counts,** also one that could not connect. With `retryPolicy: NONE` a callout makes one try.
- **No wait for a member.** A callout that an endpoint matches does not use `CYODA_DISPATCH_WAIT_TIMEOUT` to wait for a compute member to attach. When the ready time is used up and no try has succeeded, the callout ends with the error of its tries.
- **The limit.** For a callout that an endpoint matches, the longest possible time grows by the ready time and the pauses: from 155 s to 176.75 s at the defaults. See `cyoda help config grpc`.

A callout, with everything that travels with it, has at most 16 MiB. A larger one is not sent, and the operation fails with `400 WORKFLOW_FAILED`.

## WHO IS CALLING

Whoever can reach a compute node could give it false work. So cyoda sends a **callout token** with each stream, in the metadata `cyoda-callout-token`. The sidecar checks it for you.

It is a JWT signed with RS256. Its header has `typ` = `callout+jwt` and `kid`, the id of the signing key. Its claims are:

- `iss` — `CYODA_JWT_ISSUER` of the server.
- `aud` — a string: the endpoint's `url`, exactly as in the list.
- `tenant` — the tenant of the callout.
- `iat`, `exp` — issued at and expiry, in seconds since 1970. The life is `CYODA_CALLOUT_READY_TIMEOUT_MS` plus `CYODA_CALLOUT_PASS_ALLOWANCE`, 50 seconds at the defaults.
- `jti` — an id of its own.

It names no user, and cyoda's API refuses it as a bearer token. In mock IAM mode there are no signing keys and cyoda sends no callout token.

A compute node without the sidecar must check:

- the signature, with algorithm RS256 only, against the key with this `kid` in cyoda's key set, `GET <cyoda address>/.well-known/jwks.json` (with the context path, for example `https://cyoda.example.com/api/.well-known/jwks.json`);
- that `typ` is `callout+jwt`, `aud` is its own address and `tenant` its own tenant;
- that the token has not expired.

Allow some difference between the clocks; the sidecar allows 30 seconds. Keep the key set for some minutes, and read it again when a `kid` is not in it, but not for every such token: anyone can invent a `kid`. End the stream with `Unauthenticated` when a check fails, and with `Unavailable` when the keys cannot be read.

## CALLOUTS AS HTTP REQUESTS

This is what the application gets from the sidecar, and what it answers.

**Request.** `POST` to `CYODA_SIDECAR_APP_URL`, over HTTP/1.1. It is a CloudEvent in the binary mode of the CloudEvents HTTP binding: the attributes are headers and the body is the event's data.

- `Content-Type: application/json`
- `ce-id` — the id of the event, unique per try.
- `ce-type` — `EntityProcessorCalculationRequest`, `EntityCriteriaCalculationRequest` or `EntityFunctionCalculationRequest`.
- `ce-source`, `ce-specversion` — the source, and `1.0`.
- `ce-time` — the platform time of the callout, in RFC 3339. Compute the times of a schedule from it, not from your own clock.
- `ce-cyodatxtoken` — the transaction token. Absent when the callout has no transaction to join: see CALLBACKS.
- `ce-authtype`, `ce-authid` — for whom the work is done.
- `ce-authexectype`, `ce-authexecid`, `ce-authclaims` — who does it, and with which roles. `ce-authclaims` is absent when there are none.

A space, `"`, `%`, and every character outside printable ASCII are percent-encoded in a `ce-` header, as UTF-8 bytes. Decode the values you use, for example a user id.

The body is the JSON that a compute member gets on its stream. `cyoda help grpc` gives its fields, and *Auth context on dispatched events* there explains the identities. `cyoda help cloudevents json` prints the JSON Schemas.

**Answer.** Status `200`, `Content-Type: application/json`, and as the body the JSON that a compute member sends as its response:

- `id` — a new id of your own.
- `requestId` and `entityId` — from the request. An answer whose `requestId` is absent or another is refused.
- `success` — `true` if absent. A failure says `false` and has an `error` with `code`, `message` and `retryable`.
- For a processor: `payload` with the changed entity, `{"type": "JSON", "data": {...}}`. The entity becomes exactly this `data`, so send all of it, also what you did not change. Leave `payload` out when nothing changed.
- For a criterion: `matches`, `true` or `false`, and with `false` a `reason` if you like. `matches` is required on success.
- For a function: `result` and `resultKind`. For a schedule, `resultKind` is `"Schedule"` (see `cyoda help workflows`, SCHEDULED TRANSITIONS).

Always answer a failure of your own logic with `200` and `success: false`. The message then reaches the client. An HTTP error status loses it.

**What cyoda makes of the outcome.** "Another try" in this list means: if tries are left, and only for a criterion, a function, or a processor with `idempotent: true`. When several tries failed, the client can get `503 CALLOUT_FAILED`, which lists them, instead of the code given here.

- `200` with `success` absent or `true` — the callout succeeded.
- `200` with `success: false` — no other try. The client gets `400 WORKFLOW_FAILED` with your message, cut to 512 characters, and your `retryable`.
- `200` with a body that is not JSON, another `Content-Type`, an absent or other `requestId`, or a field of the wrong type — no other try, `400 WORKFLOW_FAILED`.
- A body over 16 MiB — no other try, `400 WORKFLOW_FAILED`.
- A status from 500 to 599 — another try. `503 COMPUTE_MEMBER_DISCONNECTED`, retryable.
- Any other status, redirects included — no other try, `400 WORKFLOW_FAILED`. Redirects are not followed.
- The connection to the application is lost before the whole answer has come — another try. `503 COMPUTE_MEMBER_DISCONNECTED`, retryable.
- No answer within the answer limit — another try. `503 DISPATCH_TIMEOUT`, retryable.
- The sidecar cannot connect to the application, or cyoda cannot connect to the endpoint — another try for every callout, `idempotent` or not, because the application did not get the work. `503 COMPUTE_MEMBER_DISCONNECTED`, retryable. If the application had already made a callback for this try, `idempotent` counts.
- The endpoint is not ready in time — `503 DISPATCH_TIMEOUT`, retryable.

**When cyoda gives up.** When a callout ends without your answer, because its time is over or its client has gone, the sidecar closes the connection to the application. Stop the work then: its callbacks are refused, and an answer reaches nobody.

**More than once.** The same work can reach you again in two ways:

- **Another try of the same callout.** It has the same `requestId`. Another instance may still be working on the earlier try, and what its callbacks have written can still be there (`cyoda help workflows`, *Repeating a processor*).
- **A new callout for the same work,** with a new `requestId`. This happens when the client repeats an operation, or when cyoda runs a scheduled transition again.

For a new callout, do not assume that what you did before is gone:

- What callbacks with the transaction token wrote is undone when that transaction is rolled back. It stands when the transaction was committed. That is so when a later `COMMIT_BEFORE_DISPATCH` processor of the same run had committed it before the operation failed, and when the operation succeeded but its client did not get the answer and repeats it. See `cyoda help workflows`, *What a failed callout leaves behind*.
- What you did without the token, or in other systems, always stands.

So `requestId` alone does not protect against doing the work twice, in cyoda or outside it. Take a key from your own data that is the same for every repeat, for example the order's number with the name of the step:

- **Before you create an entity in a callback,** search for the one with this key, and create it only if it is not there. A composite unique key on its model (`cyoda help models`) is a second guard, but no replacement for the search: with the transaction token the callback that creates the second entity succeeds, and then the commit is refused, so that the whole operation fails with `409 UNIQUE_VIOLATION`. Without the token, the create itself gets this error.
- **Before you charge a card or send a message,** give the key to the other system as its idempotency key.

Each callout comes on a connection of its own, and many can come at the same time. The sidecar does not limit their number. Limit it on the platform, or in the application.

## CALLBACKS

A **callback** is a request to cyoda that the application makes while it works on a callout. Send it to the sidecar in place of cyoda, with the path you would use with cyoda: `http://127.0.0.1:8091/api/entity/...`. REST works over HTTP/1.1 and HTTP/2, gRPC over HTTP/2 without TLS on the same port. gRPC methods have no context path.

- **Write `127.0.0.1`, not `localhost`.** The port is open on IPv4 only, and `localhost` can mean `::1`.
- **The host must be `localhost` or a loopback address.** A request with another `Host` gets `403 FORBIDDEN`.
- **Do not copy a browser's headers.** If your application passes on headers of the requests it receives, leave out `Origin` and `Sec-Fetch-Site`. With them a callback can be refused with `403 FORBIDDEN`, as a request from a browser.

**In the transaction of the callout.** Send the value of `ce-cyodatxtoken` as the header `X-Tx-Token` (REST) or the metadata `tx-token` (gRPC). The callback then sees what the operation has written, and its own writes are kept or undone with the operation. The sidecar sends it to cyoda on the stream of the callout, so it reaches the right cyoda node. The rules of such requests are in `cyoda help grpc` (*What a compute member must do*): one at a time, no change of models or workflows, and no write to the entity the callout is for.

**Outside it.** A request without the token is an ordinary request. The sidecar sends it to cyoda's public address, at any time, also while no callout is open. A callout that runs outside a transaction has no token: for example that of a `COMMIT_BEFORE_DISPATCH` processor with `startNewTxOnDispatch: false`, or of a criterion evaluated for a read. Its callbacks are ordinary requests.

**Who the callback is from.** The sidecar adds the token of its M2M client to a request that has no `Authorization` header. Any other `Authorization` goes on unchanged. The client must be a plain client with `ROLE_M2M` in the tenant of the endpoint (`cyoda help auth clients`). In mock IAM mode no client is needed, and the sidecar takes none with `CYODA_SIDECAR_CALLER_CHECK=none`: it checks no caller there, and whoever sent it a callout would get the token. That caller gets everything the application sends in its callbacks, an `Authorization` of its own included.

**When a callback fails.** An error over REST is a JSON object with `detail` (the text) and `properties`, in which `errorCode` is the code. `properties.retryable` is `true` when you may repeat the request, and otherwise absent. In a gRPC error envelope these are `error.message`, which begins with the code, and `error.retryable`. For a callback with the transaction token:

- **`retryable` is `true`** — none of the callback's writes were kept. Wait a little and send it again with the same transaction token. An example is `503 TRANSACTION_BUSY`. Limit the number of repeats, and stay within the answer limit of the callout.
- **You cannot tell whether a write was kept** — answer the callout with `success: false`. This is so when you got no answer at all, with a `502 CALLBACK_FORWARD_FAILED` without `retryable` whose text says that cyoda may have carried the callback out, and with a `503 TRANSACTION_NODE_UNAVAILABLE` without `retryable`, which you can get when you send the callback to cyoda's public address yourself.
- **`410 CALLOUT_SUPERSEDED`** — stop. Nobody waits for your answer to this callout.
- **Any other error** — do not repeat the callback. Decide whether your work can go on without it. If not, answer the callout with `success: false`.

When you answer `success: false` because a retryable error did not go away, set `retryable` to `true` in your answer: the client then knows that it may repeat the operation. A request without the transaction token is not part of the callout: `cyoda help errors` says what `retryable` means there. If you got no answer to a write, repeat it only if doing it twice does no harm.

**Answers of the sidecar itself.** All others are cyoda's own.

- `410 CALLOUT_SUPERSEDED` — the callout of this transaction token has ended, or its stream broke. Stop working on it.
- `502 CALLBACK_FORWARD_FAILED` — cyoda gave no answer. The text says which of three cases it is. The sidecar could not connect, or could not get a token at the moment: nothing was sent, and `retryable` is `true`. Cyoda refused the sidecar's client: nothing was sent, and a repeat fails too until the settings are corrected. The connection was lost: cyoda may have carried the request out.
- `403 FORBIDDEN` — the host or the origin of the request, as above.
- `400 BAD_REQUEST` — the transaction token is empty, or there is more than one, or the request is of a kind the sidecar does not pass on, such as `CONNECT`.

Over gRPC, `entityManage`, `entityManageCollection`, `entitySearch` and `entitySearchCollection` answer in their error envelope, with the code at the start of the message. The other methods end with a gRPC status: `FailedPrecondition` for 410, `Unavailable` or `Unknown` for 502, `PermissionDenied` for 403, `InvalidArgument` for 400.

Finish every callback before you answer the callout. The answer ends the try: a callback that is still open is broken off, and a later one gets `410 CALLOUT_SUPERSEDED`.

## STARTS AND STOPS

**Compute node, start.** When the sidecar starts, it takes no callout until the application has accepted a connection. It looks only this once.

**Compute node, running.** After that the sidecar says ready for every callout and does not watch the application. Only when the application refuses the connection for a callout does it take the application to be gone: it takes no new callout, lets the open ones finish, and exits with status `1`. An application that hangs, or that cannot be reached in another way, does not end it. So let the platform probe the application itself. A TCP probe on the callout port shows nothing, because this port is open from the start.

**Compute node, stop.** On SIGTERM the sidecar takes no new callout and gives the open ones up to 10 seconds. The application must go on serving during that time, also when it gets SIGTERM at the same moment. If it stops first, its open callouts are lost.

**Cyoda.** While a node shuts down, requests in progress get up to 10 seconds to finish, and so do their callouts; with `CYODA_HTTP_SERVE_GRPC=true` it is 12 seconds for REST requests. A callout to an endpoint that is still open then is broken off. During that time REST callbacks with the transaction token work, because they go over the stream of the callout. A new gRPC callback is refused with `Unavailable`, and a request without the token can fail, because the node takes no new connections. See `cyoda help run` (SHUTDOWN TIMING).

## WITHOUT THE SIDECAR

A compute node can serve the protocol itself. `cyoda help grpc proto` prints the proto files; the service is in `callout-service.proto`:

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
```

Cyoda is the client, and one stream is one try. The full method name is `/org.cyoda.cloud.api.grpc.CalloutService/callout`. Serve it over TLS with HTTP/2 for an `https` address, and over HTTP/2 without TLS for an `http` address.

1. Check the callout token (WHO IS CALLING).
2. Send `ready` when you can take the work. It is always the first frame. If you cannot take work, end the stream with an error status instead.
3. Receive `work`: the CloudEvent that a compute member gets on `startStreaming`. The JSON is in its `text_data`, the transaction token in its attribute `cyodatxtoken`.
4. Send `answer`, `not_delivered` or `app_failed`. It ends the try, and cyoda reads nothing after it.
5. When cyoda ends the stream before that, stop the work.

The three frames of step 4 mean:

- `answer` — the response CloudEvent, of the type that belongs to the request: `EntityProcessorCalculationResponse`, `EntityCriteriaCalculationResponse` or `EntityFunctionCalculationResponse`. The JSON is in `text_data` or `binary_data`.
- `not_delivered` — your code did not get the work. Send it only when that is certain: cyoda then makes another try also for a processor that is not `idempotent`.
- `app_failed` — your code got the work and gave no usable answer. `reason` is `STATUS` (with the HTTP status in `status`), `CONNECTION_LOST`, `NOT_JSON` or `TOO_LARGE`, with the meaning given in CALLOUTS AS HTTP REQUESTS.

A stream that ends without step 4 counts as a lost connection. So does a frame that is not allowed at its place. A message has at most 16 MiB; set the receive limit of your gRPC server to that. Messages from the compute node must not be compressed. Do not log the callout token or the transaction token.

**Callbacks.** A callback with the transaction token goes back on the stream. The `tunnel` frames of both directions, put together, are the bytes of one HTTP/2 connection without TLS. The compute node is its client and cyoda its server.

- It exists only when `work` has a `cyodatxtoken`. Else `tunnel` frames end the try.
- Send `tunnel` frames only after you have received `work`. Open the HTTP/2 connection as its client, with the connection preface; cyoda answers on it. Read every `tunnel` frame until the try ends. If you make no callbacks, send none.
- Paths and answers are those of cyoda's public API: REST with the context path, gRPC without it. Any host name will do.
- Each request must carry the transaction token of this very stream, `X-Tx-Token` for REST or `tx-token` for gRPC, and nothing else will do: another or none gets `403 FORBIDDEN` (gRPC: `PermissionDenied`, or the error envelope of the four entity and search methods).
- Each request needs the `Authorization` of your M2M client.
- Divide the bytes into frames as you like, for example 32 KiB each. Read and write at the same time: if you stop reading, cyoda's side can stop too.

A request without a transaction token goes to cyoda's public address, as from any client. A request with the token may go there too, if every node behind that address can reach the others (`cyoda help cluster`). The stream works in any case.

## EXAMPLES

**A complete application in Node.js, without libraries.** It serves a processor, a criterion and a schedule function. The processor reads another entity in the transaction of the callout. An error that it throws becomes a `success: false` answer. In JavaScript, `JSON.parse` rounds a number that a double cannot hold, such as an integer above 9007199254740991: an application with such numbers needs a JSON library that keeps them.

```js
// app.mjs, for Node.js 18 or later. Start it with: node app.mjs
import http from 'node:http';
import { randomUUID } from 'node:crypto';
import { setTimeout as sleep } from 'node:timers/promises';

const CYODA = process.env.CYODA ?? 'http://127.0.0.1:8091/api'; // the sidecar's callback port

// A callback. With the callout's token it joins the callout's transaction.
// One that is refused with a retryable error is sent again, up to four times.
// That is right for callbacks with the token. Without it, let only a write that
// is safe to repeat be sent again.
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
  // Returns the order with the discount of its customer, another entity.
  async 'set-discount'(callout) {
    const order = callout.request.payload.data;
    const customer = await callback(callout, 'GET', `/entity/${order.customerId}`);
    return { payload: { type: 'JSON', data: { ...order, discount: customer.data.gold ? 10 : 0 } } };
  },
};

const criteria = {
  'is-large'(callout) {
    if (callout.request.payload.data.amount >= 1000) return { matches: true };
    return { matches: false, reason: 'the amount is below 1000' };
  },
};

const functions = {
  // Fires one hour after the platform time of the callout.
  'remind-at'(callout) {
    return { resultKind: 'Schedule', result: { fireAt: Date.parse(callout.time) + 3_600_000 } };
  },
};

function find(type, request) {
  switch (type) {
    case 'EntityProcessorCalculationRequest': return processors[request.processorName];
    case 'EntityCriteriaCalculationRequest': return criteria[request.criteriaName];
    case 'EntityFunctionCalculationRequest': return functions[request.functionName];
  }
}

async function serve(req, res) {
  const gone = new AbortController(); // cyoda has given the callout up
  res.on('close', () => gone.abort());
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  const request = JSON.parse(Buffer.concat(chunks).toString('utf8'));

  const answer = { id: randomUUID(), requestId: request.requestId, entityId: request.entityId, success: true };
  try {
    const work = find(req.headers['ce-type'], request);
    if (!work) throw new Error('this compute node does not know the callout');
    Object.assign(answer, await work({
      request,
      token: req.headers['ce-cyodatxtoken'],
      time: decodeURIComponent(req.headers['ce-time']),
      signal: gone.signal,
    }));
  } catch (err) {
    answer.success = false;
    answer.error = { code: 'FAILED', message: err.message, retryable: err.retryable === true };
  }
  res.writeHead(200, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(answer));
}

http.createServer((req, res) => serve(req, res).catch(() => res.destroy()))
  .listen(Number(process.env.PORT ?? 8080), '127.0.0.1');
// The sidecar may need the application for 10 more seconds, so it goes on serving.
process.on('SIGTERM', () => setTimeout(() => process.exit(0), 11_000));
```

**The transition that uses the processor:**

```json
{
  "name": "price",
  "next": "PRICED",
  "manual": false,
  "processors": [
    {
      "type": "externalized",
      "name": "set-discount",
      "executionMode": "SYNC",
      "config": {"calculationNodesTags": "orders", "idempotent": true}
    }
  ]
}
```

**All three on one host for development,** with mock IAM. The list names `http://127.0.0.1:8092` with `tenant: mock-tenant` and `login: none`:

```
CYODA_CALLOUT_ENDPOINTS_FILE=./endpoints.yaml cyoda

PORT=8093 node app.mjs

CYODA_SIDECAR_APP_URL=http://127.0.0.1:8093/ \
  CYODA_SIDECAR_CYODA_URL=http://127.0.0.1:8080/api \
  CYODA_SIDECAR_TENANT_ID=mock-tenant \
  CYODA_SIDECAR_PORT=8092 \
  CYODA_SIDECAR_CALLER_CHECK=none \
  cyoda sidecar
```

**The callout that the application gets,** and an answer to it:

```
POST /callouts HTTP/1.1
Content-Type: application/json
ce-specversion: 1.0
ce-type: EntityCriteriaCalculationRequest
ce-id: 0b9e5c1a-3f0e-4a55-9d0c-0f3b8a2f6c11
ce-source: cyoda
ce-time: 2026-03-01T09:30:00.123456Z
ce-cyodatxtoken: <transaction token>
ce-authtype: user
ce-authid: alice
ce-authexectype: service
ce-authexecid: backend
ce-authclaims: ROLE_M2M

{"id":"<requestId>","requestId":"<requestId>","entityId":"<entityUUID>","criteriaId":"is-large","criteriaName":"is-large", ...}

HTTP/1.1 200 OK
Content-Type: application/json

{"id":"<a new id>","requestId":"<same requestId>","entityId":"<entityUUID>","success":true,"matches":false,"reason":"the amount is below 1000"}
```

## SEE ALSO

- cli.sidecar
- config.grpc
- grpc
- workflows
- auth.clients
- auth.integration
- cluster
- run
- errors.COMPUTE_MEMBER_DISCONNECTED
- errors.DISPATCH_TIMEOUT
- errors.CALLOUT_FAILED
- errors.CALLOUT_SUPERSEDED
- errors.CALLBACK_FORWARD_FAILED
- errors.WORKFLOW_FAILED
