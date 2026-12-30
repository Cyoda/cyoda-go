# `memory` storage plugin

## Capabilities

Ephemeral, in-process state — no disk I/O, no network round-trips, no
query planner on the hot path. The memory plugin's latency profile
sits an order of magnitude ahead of any persistent backend: a full
SI+FCW transaction (begin → read-modify-write → commit) completes in
the low microseconds rather than the milliseconds a Postgres
round-trip takes.

That performance envelope makes the memory plugin particularly
effective as the **state-backing for high-throughput digital-twin
workloads** — an agentic software factory where an agent swarm drives
thousands of scenario executions per second against a behavioural
twin of a production entity, or a simulation that replays weeks of
production state-machine behaviour in seconds. Same workflow
semantics, same FSM engine, same SI+FCW guarantees as the persistent
backends — without the durability trade-off.

## Concurrency model

The memory plugin implements Snapshot Isolation with
First-Committer-Wins (SI+FCW) entirely in-process. The concurrency
controller is the plugin itself — there is no underlying database
doing conflict detection.

**Locking primitives:**

- **Service-level `sync.RWMutex`** on `StoreFactory` — serializes
  writes to the shared entity data maps during transaction commit.
- **Per-transaction `OpMu`** (`sync.RWMutex` on `TransactionState`) —
  gates concurrent operations within a single transaction and ensures
  in-flight operations complete before commit/rollback.

**Per-transaction state:**

Each transaction captures a `SnapshotTime` at `Begin()`. Reads see data
whose submit time is at or below the snapshot. Writes are buffered in a
per-transaction `Buffer` map. At commit time, the committed log is
scanned for conflicts.

**Submit-time floor.** Every stamped submit time — a commit's and a
direct write's alike — is `max(now, lastSubmitTime + 1µs)`, so stamps are
strictly increasing whatever the clock does (a coarse clock, an NTP step,
a frozen test clock). `Begin` floors its snapshot to `lastSubmitTime` and
then reserves it as the new floor, both under `tm.mu`. Flooring keeps the
snapshot from landing below a write already stamped; reserving keeps the
next write from stamping *at* the snapshot, which the "at or below" rule
above would count as visible to a transaction that began before it.

```go
type TransactionState struct {
    ID           string
    TenantID     TenantID
    SnapshotTime time.Time
    ReadSet      map[string]bool      // entity IDs read
    WriteSet     map[string]bool      // entity IDs written
    Buffer       map[string]*Entity   // buffered writes
    Deletes      map[string]bool      // buffered deletes
    OpMu         sync.RWMutex         // per-tx operation gate
    Closed       bool
    RolledBack   bool
}
```

**Commit sequence (critical section):**

```
1. Acquire tx.OpMu.Lock()          -- wait for in-flight ops to finish
2. Acquire factory.entityMu.Lock() -- exclusive access to shared data
3. Take tm.mu, and release it at 4 -- scan committed log
4. FOR EACH committed_tx where seq > tx's snapshot commitSeq:
     IF committed_tx.writeSet intersects (tx.ReadSet UNION tx.WriteSet):
       ABORT -> ErrConflict
5. Check the staged scheduled-task ops: they must not leave two
   RUNNING tasks on one entity (checkOneRunning; a breach is a
   defect and panics, before anything is written)
6. Refuse the commit when an entity the transaction wrote exists under
   another model by now -> ABORT -> ErrEntityModelMismatch
   Read the unique-key definitions of the stored model of every
   buffered entity (modelKeys; no state check, a missing model has no
   definitions). Compute each buffered entity's claims from its buffered
   bytes with that model's definitions:
     partial key -> ABORT -> ErrPartialUniqueKey
     a value two buffered entities claim, or a committed claim held by
     an entity the transaction neither wrote nor deleted
                 -> ABORT -> ErrUniqueViolation
   (deleted entities need no model)
7. Stamp submitTime = max(now, lastSubmitTime + 1µs); record it as the floor
8. Release the claims of every buffered and deleted entity, then
   flush tx.Buffer to factory.entityData (deep copy) and insert the
   final entities' claims
9. Apply tx.Deletes (append tombstone versions). Each version of steps
   8 and 9 also updates its model's tree and counts (appendVersion)
10. Apply the staged scheduled-task row writes (applyTaskOps)
11. Append to committedLog: {txID, seq, submitTime, writeSet}
12. Record submitTime in submitTimes map
13. Remove from active map
14. Prune committedLog (entries older than oldest active snapshot)
15. Release entityMu, then tx.OpMu
```

`tm.mu` is not held across steps 3–15. It is a leaf lock, taken and released
three times: for the conflict scan (steps 3–4), inside `nextSubmitTime` for the
stamp (step 7), and for the commit-log append, the submit-time record and the
prune (steps 11–14). Everything in between runs under `entityMu`, which is what
makes the flush atomic. Each acquisition still follows the one order below.

Every claim is released before any is inserted, so a swap of key values
between two entities of one transaction is judged only on its final state. A
save outside a transaction runs the same definitions read and claim check under
`entityMu`. The store checks no model state: the API keeps the model rules
(`cyoda help models`, LIFECYCLE).

This is first-committer-wins: the transaction that reaches step 4
first wins; any concurrent transaction whose read-set or write-set
intersects the winner's write-set is aborted with `common.ErrConflict`
when it attempts to commit.

Conflict detection keys on `commitSeq` — a counter incremented under
`tm.mu` — not on the submit time. Wall-clock times tie under a coarse or
frozen clock even for commits that are genuinely ordered, and a tie there
fails open: the later commit would be excluded from the earlier
transaction's check. `Begin` captures the snapshot time and the snapshot
`commitSeq` in one `tm.mu` critical section, so the two orderings cannot
disagree. Submit times order *visibility*; sequence numbers order
*commits*.

**TOCTOU guard:** A `committing` map prevents double-commit races.
The lock acquisition order — `tx.OpMu` → `factory.entityMu` → `tm.mu` —
is uniform across the plugin; all commits take locks in the same order,
so there is no cycle.

**Committed-log pruning:** After each commit, entries older than the
oldest active transaction's snapshot time are removed. When no
transactions are active, the entire log is cleared. The log therefore
grows only as long as there are concurrent transactions in flight.

**`submitTimes` retention:** Submit times survive log pruning so that
late `GetSubmitTime(txID)` lookups still resolve. Entries are evicted
on a 1-hour TTL (`submitTimeTTL` in `txmanager.go`) — the map is
bounded, not growing without limit.

## Transaction manager

The memory plugin implements `spi.TransactionManager` directly —
there is no underlying engine to delegate to, so the plugin IS the
concurrency controller for its SI+FCW contract. The manager owns
the per-transaction read/write sets and the committed-log window
used for conflict detection. Reference: `plugins/memory/txmanager.go`.

## Data model and schema

No persistence. All state lives in Go data structures inside the
process. Restart loses everything. Data structures mirror the
entity / model / workflow / KV / message / audit / search
boundaries defined by the SPI — see `plugins/memory/<type>_store.go`
for each (`entity_store.go`, `model_store.go`, `kv_store.go`,
`message_store.go`, `workflow_store.go`, `sm_audit_store.go`,
`search_store.go`).

### Model-wide reads

`StoreFactory.entityData` holds every version of every entity. For the reads of
a whole model (list, search, count, statistics, conditional delete), the plugin
also keeps, per model, its live entities at every instant
(`plugins/memory/model_history.go`):

- **A tree per commit.** The live entities are in an immutable balanced tree
  ordered by entity ID. A write makes a new tree that shares all nodes with the
  previous one except those on the path to the written entity. Each tree is kept
  under the submit time from which it holds.
- **Counts by state.** For each state, the number of live entities and the
  submit time from which it holds.

A read finds the tree for its instant (now, a `pointInTime`, or the
transaction's snapshot) by binary search and then reads it without a lock. A page
costs the logarithm of the model's size plus the page, and a count or count by
state costs a lookup per state. Neither the length of the history nor the
tenant's other models add to it. Inside a transaction, the transaction's own
writes are applied to the tree of its snapshot for each read, so a read
costs more, the more the transaction has written: with 10,000 entities written,
a count takes about 2 ms and a page about 5 ms.

The price is paid on writes. Measured, a save outside a transaction takes about
1.3 µs in a model of 1,000 entities and 2 µs in one of 100,000 (0.8 µs without
the tree), and a version keeps some 400 to 700 bytes more.

## Canonical entity-ID order

`GetPage` (paged entity listing), the entity-ID tie-break under a
user-field `OrderBy`, and an explicit entity-ID `OrderBy` all order by the
memory plugin's canonical entity-ID order: **byte-wise ascending**, Go's
native `<` string comparison. This order is stable and deterministic but is
**not** guaranteed identical to another storage engine's canonical order —
each in-house backend documents byte-wise ascending as its native
behaviour, but a client that depends on cross-backend identical list order
is relying on an accident, not a contract. See `docs/cloud-parity/` for the
public-API-facing statement of this rule.

## Configuration (env vars)

The memory plugin has no plugin-specific environment variables. It is
the default backend when `CYODA_STORAGE_BACKEND` is unset or set to
`memory`. All cyoda-go core env vars (admin listener, cluster,
search, etc.) apply normally — see
[`../ARCHITECTURE.md`](../ARCHITECTURE.md) §9.

## Operational notes and limits

- Process-local; data lost on restart.
- Single-process only — multiple cyoda processes against the "same"
  memory plugin would have independent state (there is no shared store).
- No persistence snapshots. Pair with periodic exports to a durable
  backend if agent/simulation results matter beyond the session.
- Tenant isolation is application-layer only (same trust model as the
  SQLite plugin).

## When to use / when not to use

**Use:** tests, short-lived local dev, parity baselines, high-throughput
digital-twin simulations where durability is delegated to an external
snapshot mechanism.

**Don't use:** production where any restart would lose data;
multi-process deployments; anywhere durable storage is a functional
requirement.
