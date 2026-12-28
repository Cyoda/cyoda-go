# PostgreSQL: point-in-time reads cost the entities at the instant — design

Issue: #751. Milestone v0.10.0. Branch `feat/751-pit-read-cost` from release/v0.10.0 12a89a54.

## 1. Intent

A read of a model at an instant T (list, search, count, count by state, grouped statistics,
the selection of a conditional delete, async search) reads each entity the model has **ever**
held and probes its history (`pitVersionAt`, `pitLatest` in `plugins/postgres/search_base.go`).
Clients page consistently by passing the consistency time as `pointInTime` on every page, so this
is the ordinary paging path. After this change the cost follows the entities that exist at T.

**Goals**

- Fast reads at recent instants on every installation.
- Fast counts and statistics at old instants on an installation with the period table.
- The same rows, order, values and errors as today, in both modes.

**Non-goals**

- Any change to the API, the SPI, or the memory, SQLite and Cassandra backends (#752, #753).
- A limit on async search (§9).
- Reading one entity at T (`GetAsAt`): already one index lookup.

**Anti-goals.** A read that is wrong because a period row is missing. A node that behaves
differently from its peers. A mode that can be switched on an existing installation.

## 2. Facts the design rests on

1. `entities` keeps one row per entity ever created; delete is soft. The foreign key from
   `entity_versions` is `ON DELETE RESTRICT`.
2. `entities.last_modified` is the commit instant of the entity's current version. Both commit paths
   stamp it, deletes included: `stampCommitInstant` (`transaction_manager.go`) and
   `stampOwnCommitInstant` (`entity_store.go`).
3. `entities.creation_date` is the commit instant of version 1 and never changes, also when a
   deleted entity is saved again.
4. A transaction writes at most one version of an entity; versions are numbered without gaps; an
   entity's model never changes.
5. Commit stamps strictly increase (`cyoda_stamp`), so an entity's versions are ordered alike by
   version and by `valid_time`.
6. Nothing in a commit waits on a lock after `cyoda_stamp`.

Facts 2 to 5 hold for every history written by v0.9.0 or later. v0.8.x dated a version at its
transaction's start and could write two versions of an entity in one transaction, so such a history
can hold equal or decreasing dates. The migration checks the facts (§4) and refuses a database that
breaks them.

So at T: an entity with `creation_date > T` does not exist yet; one with `last_modified <= T` is
its current row (absent if deleted); any other had a different version, which history holds.

## 3. Two installation modes

`CYODA_POSTGRES_ENTITY_PERIODS`, boolean, default `true`. A value that is not a boolean is a
configuration error, not the default.

| | `true` ("with") | `false` ("without") |
|---|---|---|
| Table `entity_periods` | exists | does not exist |
| Extension `btree_gist` | required | not used |
| Commit | also inserts period rows (§5) | unchanged |
| Entities changed since T | from `entity_periods` | from `entities` and a version probe |

The mode is fixed when the schema is created, or, for a database from an earlier version, when it
is upgraded. **The table's existence is the mode**; nothing else records it. There is no command to
change it.

**Schema setup.** One migration covers both modes. The migration connection carries the mode as a
session setting, `cyoda.entity_periods` = `on` or `off`, beside the settings
`migrationRuntimeParams` already sends. The migration reads it with `current_setting(..., true)`,
creates the objects for `on`, does nothing for `off`, and raises an error for anything else, a
missing setting included. `cyoda migrate` and a booting node read the variable through one function.

**Startup check.** After the schema check, `ensureSchema` compares the variable with the table's
existence in the schema the migrations ran in. If they differ the node does not start:

> `CYODA_POSTGRES_ENTITY_PERIODS=true, but this database was installed without the period table. The
> mode is fixed at installation: set CYODA_POSTGRES_ENTITY_PERIODS=false on every node.`

and the reverse for the other case. `cyoda migrate` makes the same check. The store factory gets its
mode from the database's answer, never from the variable.

**Extension.** `btree_gist` is a trusted extension: a role with `CREATE` on the database can install
it. `runMigrationsWith` installs it on the migration connection *before* it starts the migrator, when
the mode is "with" and the period migration is still pending, so every caller that migrates gets it.
The exported `Migrate(pool)`, which test fixtures use, migrates in "with" mode; tests choose the
other mode through a test-only variant, and the test helper that migrates to a given version installs
the extension the same way. A failure there leaves
no dirty schema version, so the advice in the error works: have an administrator run
`CREATE EXTENSION btree_gist`, or set `CYODA_POSTGRES_ENTITY_PERIODS=false`, and start again. When
two nodes install it at once and one fails, that node checks whether the extension now exists and
goes on if it does. The down migration leaves the extension, which others may use.

**Upgrading an existing database** requires every node stopped first, as v0.9.0 did: a node of an
older version still running would replace versions without writing period rows. With Helm that means
scaling the release to zero before `helm upgrade`. The release notes and `cyoda help helm` say so.

**Helm.** The migration Job and the pods read one ConfigMap, so one chart value sets the variable
for both.

## 4. Schema

**Both modes** — an index that finds the entities changed since T:

```sql
CREATE INDEX idx_entities_model_modified
    ON entities (model_name, model_version, tenant_id, last_modified, creation_date);
```

Every read binds the first three columns, so their order is free for the reads. The tenant does not
lead: PostgreSQL's own foreign-key check from `entity_versions` looks an entity up by tenant and id,
its SQL cannot be changed, and for a tenant the planner has not sampled it could choose an index that
leads with the tenant and read all of that tenant's entities. This index adds no further such path.

`idx_entities_model_entity_id` stays as it is: the page walk (§6.3) needs deleted rows.

**"With" only:**

```sql
CREATE TABLE entity_periods (
    entity_id     text        NOT NULL,
    tenant_id     text        NOT NULL,
    version       bigint      NOT NULL,
    model_name    text        NOT NULL,
    model_version text        NOT NULL,
    state         text        NOT NULL,
    model_key     bigint      NOT NULL,
    period        tstzrange   NOT NULL CHECK (NOT isempty(period)),
    PRIMARY KEY (entity_id, tenant_id, version)
);
CREATE INDEX idx_entity_periods_model_period ON entity_periods USING gist (model_key, period);
```

- One row per version that is not a deletion and has been replaced. Its period is
  `[its valid_time, its successor's valid_time)`. Rows are inserted once and never updated.
- The current version has no row: `entities` holds it. A deletion has none.
- `model_key` is `cyoda_model_key(tenant, name, version)`: 64 bits of an MD5 over the three values,
  each length-prefixed. It exists so that the GiST index compares an integer. It is not an
  identity: every statement also compares `tenant_id`, `model_name` and `model_version`, so two
  models with one key cost a few extra rows and never mix.
- Row-level security is enabled with the tenant policy, as on every tenant table.
- The key order follows the rule of migration 000024: a table read by entity id leads with it.

The index on `entities` and the period table are separate migration files, each locking one table, as
000024–000027 do; the index has its entry in `migration_index_guard_test.go`.

**Check of the stored history, both modes.** The first of the two files raises an error, and changes
nothing, when any entity breaks the facts of §2: a version number missing, a version not later than
the one before it, `last_modified` different from the current version's `valid_time`, or
`creation_date` different from version 1's. The error gives the number of such entities and says
that the database holds history from before v0.9.0 and must be created anew. There is no repair:
no production database exists. golang-migrate leaves its version marked dirty after the refusal, as
after 000019's. `TestConsistencyTimeMigration_SeedsFloorFromStoredStamps` seeds a row that breaks the
facts and is corrected.

The period file fills the table from `entity_versions`, in order of the period's end, then builds the
index and analyses the table.

## 5. Writing period rows

One statement, in one Go function called by both commit paths, after their stamp statements:

```sql
INSERT INTO entity_periods (entity_id, tenant_id, version, model_name, model_version, state, model_key, period)
SELECT p.entity_id, p.tenant_id, p.version, p.model_name, p.model_version, p.state,
       cyoda_model_key(p.tenant_id, p.model_name, p.model_version),
       tstzrange(p.valid_time, n.valid_time, '[)')
  FROM entity_versions n
  LEFT JOIN entity_versions p
    ON p.entity_id = n.entity_id AND p.tenant_id = n.tenant_id AND p.version = n.version - 1
 WHERE <the versions this commit stamped> AND n.version > 1
   AND p.change_type IS DISTINCT FROM 'DELETED'
```

- **Fails closed.** A missing predecessor gives a row of NULLs, which `NOT NULL` refuses, and a
  predecessor not before its successor gives an empty or invalid range, which is refused too. The
  commit fails; it never commits without its period row.
- **Which versions.** The transaction path selects by `transaction_id`, the other path by the
  primary key of the version it wrote, as their stamp statements do. A savepoint rollback therefore
  removes the version and with it the period row.
- **No lock wait after the stamp.** The insert can only conflict on a primary key another open
  transaction inserted for the same entity, and every write holds that entity's `entities` row lock.

## 6. Reading at T

### 6.1 Two parts

Every model-wide read at T is `unchanged UNION ALL changed`:

- **unchanged:** `entities` with `NOT deleted AND last_modified <= T`.
- **changed, "with":** `entity_periods` with `period @> T`. A read that needs more than the entity id,
  version, model and state joins `entity_versions` by primary key.
- **changed, "without":** `entities` with `last_modified > T AND creation_date <= T`, the version
  probe of today (`pitVersionAt`), and the deletion filter. It names the tenant with `tenantParam`:
  with a plain parameter, PostgreSQL walked every row of a tenant it had not sampled (80 ms and
  151,850 pages against 1 ms and 272 pages at a recent T).

The parts are disjoint and one statement reads both, on one snapshot. The changed part has one
builder per mode behind one function; nothing else in the package depends on the mode except §5 and
the startup check. Today's walk over every entity (`pitLatest` and what is built on it) is deleted.

### 6.2 Which read uses what

| Read | Statement |
|---|---|
| `Count`, `CountByState`, statistics by state alone with no condition or a condition on state | both parts, no document; "with" reads no version row |
| other statistics, `Search`, `Iterate` | both parts; the filter is applied inside each part |
| `GetPage` at T | the page walk (§6.3) |

- **Documents** are read at most once per row, as today (`docOnceScanQuery`), in each part.
- **Operator indexes** serve the filter of the unchanged part. It reads `entities`, so its filter is
  rendered over `currentRoot`, as a current-state read is. The changed part never uses them. No
  operator's index gives the order of a sort, now or at T: a direct search returns every match or
  is refused and `Iterate` has no limit, so neither can stop early. Sort keys read the decompressed
  document.
- **Limits.** Where `Search` has a `LIMIT`, each part stops at it and the outer statement orders the
  merged rows. A part is not ordered on its own: the planner could then walk an index that holds
  every entity the model ever had. A search of the current state has the same form, with one part.
  The `LIMIT` is one more than the search may return, so a part that is
  cut means a refused search, and which rows it gave does not matter. A search with a residual has
  no `LIMIT`, as today.
- **Statistics** put only the filter into each part. Grouping, aggregates and the bucket limit run
  once, above the `UNION ALL`: a group can have members in both parts.
- A filter is planned once per part, because the two parts name the document differently. Both
  plans have the same residual, because the split (`spi.PlanPushdown`) does not see the document's
  name.

### 6.3 The page walk

`GetPage` at T walks `idx_entities_model_entity_id` in entity-id order, skips entities that do not
exist at T by `creation_date`, `deleted` and `last_modified`, takes the current row or probes the
history per entity, and stops at offset + limit. It is the same statement in both modes. Its speed
depends on PostgreSQL choosing this index and stopping early, also for a tenant it has not sampled,
where the new index of §4 is a tempting alternative; the plan test names this statement (§8).

Its cost is offset + limit plus the entities it skips. A model that holds many more dead entities
than live ones skips many: 13–18 ms for a first page with 1,000,000 entities ever and 5,000 live
(§8). A current-state page skips deleted rows in the same way.

## 7. Correctness

**The reference.** A test-only query answers "the entities of model M at T" from `entity_versions`
alone: per entity the highest version with `valid_time <= T`, if it is not a deletion. It uses
neither `entities` nor `entity_periods`.

**The differential test** runs through the store's own API, in both modes: random histories of
creates, updates, deletes and re-creates, inside and outside transactions, with savepoint rollbacks,
over two models and two tenants. At every version's instant, one microsecond before it, and before
and after all history, each reader of §6.2 is compared with the reference: ids, versions, states,
documents and order. It is shown to fail when the period's end is moved by one microsecond and when
one period row is removed.

**Coverage matrix.** The change adds no endpoint, status or error code, so there is no error table;
the only new errors are at startup and in `cyoda migrate`.

| Scenario | plugin tests | parity | e2e |
|---|---|---|---|
| differential test, both modes | ✓ | | |
| SPI conformance suite, both modes | ✓ | | |
| existing point-in-time scenarios, HTTP and gRPC, default mode | | ✓ (existing) | ✓ (existing) |
| an HTTP list, search, count and statistics at T, "without" | | | ✓ one test |
| entity deleted after T is in list, search, count and statistics at T; deleted before T is not | ✓ | ✓ if no scenario has it | |
| commit refused when a predecessor version is missing or not earlier | ✓ | | |
| migration: fresh and filled database, both modes; missing setting; down | ✓ | | |
| migration refuses each kind of broken history of §4, both modes, and changes nothing | ✓ | | |
| extension cannot be installed: clear error, schema not dirty, start with `false` succeeds | ✓ | | |
| a group with members in both parts is one bucket, with aggregates and at the bucket limit | ✓ | | |
| startup check: both mismatches, with and without auto-migrate; malformed value | ✓ | | |
| tenant isolation with two models forced onto one `model_key` | ✓ | | |
| plans: §8 | ✓ | | |

## 8. Cost

Measured on PostgreSQL 18 with SQL of these shapes (scripts archived outside the repository). Counts
and counts by state, median ms, warm. "With" reads no version row, except where marked:

| Data | T | today | "with" | "without" |
|---|---|---|---|---|
| 7,500 entities per model | recent | – | 2–3 | 2–4 |
| | old | – | 2–4 | 13–25 |
| 25,000 entities per model | recent | 177–203 | 9–12 (joining versions) | 12–13 |
| | old | 79–198 | 28–47 (joining versions) | 82–131 |
| 300,000 ever, 5,000 live, tenant not sampled | recent | – | 1.1 | – |
| | old | – | 2.1–2.4 | – |
| 150,000 ever, 5,000 live, tenant not sampled | recent | – | – | 1.0 |
| | old | – | – | 18–55 |
| 1,000,000 ever, 5,000 live | recent | 13,400–20,500 | 1.4–1.9 (joining versions) | 1.4–11 |
| | old | 2,450–6,400 | 43–560 (joining versions) | 63–772 |

- The first two rows cover fresh and reused (generic) plans; both cost the same within these ranges.
- Reads that return documents join the version in both modes, so their gain at an old T is the
  smaller one of the "joining versions" rows.
- A first page by the walk: about 0.45 ms at any T with 25,000 entities per model.
- The new index on `entities` added about 0.05–0.2 ms to a write transaction, and ends HOT updates of
  `entities`: each update adds an entry to every index of the table, an operator's included.
- `entity_periods` takes about 400 bytes per replaced version with its indexes in a running
  installation, and about 300 when they are freshly built, as the migration leaves them. Filling it
  took 1.1 s for 103,047 rows.

**Plan tests.** `tenant_index_plan_test.go` gains the new statements in both modes, for a tenant the
planner has not sampled, the page walk included, and the period insert. Only the changed part
"without" (§6.1) names its tenant with `tenantParam`, and the rule text in `tenant_param.go` gains
that exception. Other listings of such a tenant can read more than they need until the operator runs
`ANALYZE`, as the documentation advises. The seed gains many deleted entities beside few live
ones, and its `last_modified` values are corrected to match the versions it writes (§2, fact 2). A
separate test fixes the live set, multiplies the entities that ever existed, and fails if the buffers of a count at a recent T grow (both modes), or at an old T ("with").

**Before the PR.** `scripts/perf.sh`, tier M, before and after, both modes, with entries added for an
old instant. The harness loads its tables with bulk SQL after migrating, so it must also fill
`entity_periods`, and check the filled rows against the reference query of §7. Required, or the
numbers go to Paul before merging:

- writes (`tx_update`, `tx_create`, `tx_delete`) in "with" mode within 10% of the current ones;
- a count at an old T in "with" mode at most twice a count at a recent T, and at least three times
  faster than in "without" mode.

## 9. What this does not give

An async search records every match; `IterateOptions` has no limit. So a "latest 10 orders" at T
still reads and stores every order. An operator's index can serve its condition, not its sort: the
matches are sorted above the two parts. A limit on async search is an API addition and is not part of this design.

## 10. Documentation

- `cyoda help config database` and `README.md`: the variable, the two modes, that the mode is fixed
  at installation, and the extension requirement. `DefaultConfig()` where the plugin's defaults are
  listed.
- `cyoda help crud`: how PostgreSQL resolves an instant, grouped statistics at an instant, and which
  reads at T use operator indexes (the text now says async search and reads with `pointInTime` use
  none). `cyoda help helm`: the chart value and the full stop before an upgrade. `cyoda help cli
  migrate`: the extension, the mode mismatch and the refusal of history from before v0.9.0.
- `docs/PRD.md`, `docs/ARCHITECTURE.md`, `docs/plugins/POSTGRES.md`: the descriptions of the
  per-entity walk.
- `docs/adr/0006`: the decision and its alternatives. `CHANGELOG.md`, with the full stop and the
  refusal of history from before v0.9.0. `COMPATIBILITY.md` if the
  chart version changes.
- No `docs/cloud-parity/` entry: the contract does not change.

## 11. Left to the builder

File layout, names of Go functions, the exact SQL of each statement as long as §6 holds, whether
the state condition is also applied to the period row, and the order of the work, except that the
two-part read in "without" mode comes first: it is the smaller step and the base of the other.
