# SQLite: point-in-time and in-transaction reads cost the entities at the instant — design

Issue: #752. Milestone v0.10.0. Branch `feat/752-sqlite-pit-read-cost` from release/v0.10.0 8c05c270.
SPI: cyoda/cyoda-go-spi#95 (differential conformance case).

## 1. Intent

A model-wide read at an instant T on SQLite groups every version of the model at or before T
(`latestVersions` under `snapshotBase`, `plugins/sqlite`). Every model-wide read inside a transaction is
such a read, at the transaction's snapshot time. After this change the cost does not follow the number of
versions, nor read the rows of entities deleted before T.

**Goals.** Fast lists, searches and counts at recent instants and inside transactions. The same rows, order,
values and errors as today.

**Non-goals.** Any change to the API or the behaviour behind the SPI. Reading one entity at T (`GetAsAt`,
`getSnapshot`): already one index lookup. A second copy of the history (period table, R*Tree): §7.

## 2. Facts the design rests on

1. `entities` keeps one row per entity ever created; a delete is soft and sets `deleted = 1`.
2. `entities.updated_at` is the `submit_time` of the entity's current version, deletes included;
   `entities.created_at` is the `submit_time` of version 1 and does not change.
3. Versions are numbered from 1 without gaps, and `submit_time` strictly increases with the version
   (`nextSubmitTime`). A transaction writes at most one version of an entity. An entity's model never changes.
4. The current version's row and the `entities` row hold the same metadata and, unless deleted, the same data.
5. A write whose `submit_time` is at or before a transaction's snapshot time is visible to that transaction's
   reads (the commit gate).

So at T: an entity with `created_at > T` does not exist yet; one with `updated_at <= T` is its current row
(absent if deleted); any other is its latest version at or before T, absent if that is a deletion.

The migration checks facts 2 and 3 on the stored history and refuses a database that breaks them, as
PostgreSQL's migration 000028 does. It also checks that every version belongs to an entity of its model
(SQLite has no foreign key for it) and that `deleted` agrees with the current version. There is no repair: no production database exists.

## 3. Schema: migration 000018

- `idx_entities_model_changed` on `entities (tenant_id, model_name, model_version, updated_at + 0,
  created_at + 0, entity_id)`: finds the entities changed since T.
- `idx_entities_model_id` gains `deleted + 0, updated_at + 0, created_at + 0` after `entity_id`: the page walk
  tells from the index which entities existed at T.
- These two hold deleted entities. Their extra columns are expressions, which only the statements of §4 (and
  the current-state page, for `deleted + 0`) spell so. By the bare columns SQLite prefers them to the indexes on
  live entities for a client's condition or sort on the last update or creation time, and reads every deleted row.
- `idx_entities_model` is created again unchanged, to be the newest: SQLite takes the newest of the indexes it
  rates alike.
- `idx_entities_state` gains `0 + updated_at` after `state` and keeps `WHERE deleted = 0`: alone, it answers a
  count or count by state of the unchanged entities.
- `idx_entity_versions_model` is dropped: no statement uses it any more.

One explicit transaction, the check its first statement, so a refusal changes nothing; golang-migrate leaves the
version marked dirty, as after any refused migration. The down migration restores the indexes of version 17.

## 4. Reading at T

**Two parts**, disjoint, in one statement joined with `UNION ALL`:

- *unchanged*: `entities` with `deleted = 0 AND 0 + updated_at <= T`. Operator indexes and the state index serve this
  part's condition.
- *changed*: `entities` through `idx_entities_model_changed` (named with `INDEXED BY`, unless the
  condition tests the entity id, which then finds the entity itself) with
  `updated_at > T AND created_at <= T`; for each, one seek in `idx_entity_versions_submit_time` for its latest
  version at or before T, which is dropped when it is a deletion.

**The page walk**: `idx_entities_model_id` (named) in entity-id order, skipping entities with
`created_at > T`, and those deleted by T, then the same seek per entity. It sorts nothing and stops at the
page's end.

| Read | Statement |
|---|---|
| `Search`, `Iterate`, at T or inside a transaction | both parts |
| `Count`, `CountByState`, at T or inside a transaction; `DeleteAll` inside a transaction | both parts, no document |
| `GroupedAggregate` at T | both parts; grouping and aggregates run once, above them |
| `GetPage`, at T or inside a transaction | the page walk |

- The condition is applied inside each part. Both parts expose the same column names, `deleted` included
  (0 for a version), so a condition is rendered once, in the form the current state uses. Its arguments are numbered and bound once.
- An OR of two terms gets a third that matches no row: SQLite combines the conditions of an OR of exactly two
  terms pairwise, and nested or side by side these exhaust its memory at 20 levels.
- A part projects the document, or a value of it, only when the read uses it.
- A condition is pushed when it has at most 800 leaves and at most 100 members of ANDs on a path to a leaf. Of an
  outer AND over a bound the members that fit are pushed, of anything else nothing, and the Go re-check decides,
  now and at T: SQLite refuses an expression 1,000 deep and plans in time quadratic in the entries, slowest for
  ANDs on a file with operator indexes and statistics. A request may have 10,000 entries.
- Where a search has a `LIMIT` in SQL, each part stops at it. It is one more than the search may return, so a
  part that is cut means a refused search. The order is asked for above the parts
  (SQLite may sort each and merge). A subquery with a `LIMIT` around each part (-1 for none) also keeps SQLite from pushing the order into the
  part, where it would walk every deleted entity in entity-id order.
- Documents are read once per row by a condition, sort key or group, and once more, after the sort, for output.

## 5. Tests

No endpoint, status or error code changes, so there is no error table.

| Scenario | plugin | SPI conformance | parity / e2e |
|---|---|---|---|
| every reader at every instant equals a reference computed from the recorded history | | ✓ new case, all backends | |
| the same readers inside a transaction, with later commits, equal the reference at the snapshot | | ✓ same case | |
| existing point-in-time and in-transaction behaviour over HTTP and gRPC | | | ✓ existing |
| plans of every statement of §4: without statistics, analysed, tenant grown since | ✓ | | |
| cost flat: more versions, more deleted entities, same live set | ✓ | | |
| a condition of 800, 801 and 10,000 entries, now and at T | ✓ | | ✓ new scenario |
| a condition or sort on a date, current state: no deleted row read | ✓ | | |
| migration: up, down, refusal of each kind of broken history changing nothing | ✓ | | |

The cost test counts work, not time (`sqlite3_stmt_status` steps). The conformance case is shown to fail on a deliberately wrong reader.

## 6. Cost

Prototype, median ms, documents of about 1 KB; "old" is 30% into the history:

| Read | Data | before | after |
|---|---|---|---|
| count by state, recent T | 10,000 live, 40 versions each | 133 | 3.5 |
| | 5,000 live, 200,000 deleted | 750 | 1.8 |
| count by state, old T | 10,000 live, 40 versions each | 114 | 30 |
| | 5,000 live, 200,000 created after T | 56 | 33 |
| first page, recent T | 5,000 live, 200,000 deleted | 767 | 0.5 |
| update, 100 per transaction | | 24.2 | 20.8 |

At an old T the changed part also passes over the index entries of entities created after T, 0.1–0.3 ms per
1,000. A walk passes over the index entries of deleted entities: about 40 ms to the end of a model with 5,000
live and 200,000 deleted.

## 7. Not chosen: R*Tree over periods

Measured beside the above: 10 and 5 ms for the two old counts, no gain for reads that return documents, and
updates 15–25% slower. It is a second copy of the history that every commit must keep correct, and every program
that writes entities in the file would need the extension. Only the changed part would differ, so it can be added
later.

## 8. Documentation

`docs/plugins/SQLITE.md`, `docs/ARCHITECTURE.md` §4.7, `docs/PRD.md`, `cyoda help crud` (which reads operator
indexes serve on SQLite), `CHANGELOG.md` (with the migration's refusal), ADR 0007, `COMPATIBILITY.md` for the SPI
pin. No `docs/cloud-parity/` entry: the contract does not change.
