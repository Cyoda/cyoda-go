# 0006. PostgreSQL: Point-in-Time Reads and the Period Table

**Status:** Accepted
**Date:** 2026-12-27

## Context

A read of a model at an instant T (list, search, count, count by state, grouped
statistics, the selection of a conditional delete, async search) must return
every entity that existed at T, in its version at T. Clients page consistently
by passing one consistency time as `pointInTime` on every page, so a read at a
recent instant is the ordinary paging path. Reports read counts and statistics
at old instants.

`entities` keeps one row per entity ever created, because a delete is soft.
`entity_versions` holds every version. A read that visits each row of
`entities` and probes the history for its version at T costs one probe per
entity the model has *ever* held, at any T, however few of them exist at T.

The stored history has properties a read can use. Commit stamps strictly
increase, a transaction writes at most one version of an entity, versions are
numbered without gaps, `entities.last_modified` is the commit instant of the
current version and `entities.creation_date` that of version 1. So the current
row of an entity not changed since T is its version at T.

Constraints: a read must never be wrong because a helper row is missing
(correctness over availability); every node of a cluster must behave alike; the
API, the SPI and the other backends do not change.

## Decision

1. **A read at T has two parts.** One statement joins with `UNION ALL` the
   entities unchanged since T, taken from `entities`, and those changed since,
   whose version at T comes from the history. The filter is applied inside each
   part, so the state index and an operator's data-field indexes serve it in
   the unchanged part. The parts are not ordered: a search is sorted above
   both, and no operator's index serves its sort. A page of a model at T walks
   the entity-id index instead and stops at the page's end.

2. **The period table finds the changed part.** `entity_periods` holds one row
   per replaced version that is not a deletion, with the period in which it was
   current and its state. A GiST index on the model and the period finds the
   rows whose period holds T. The commit that replaces a version inserts the
   row, and fails if it cannot.

3. **The period table is an installation mode.** `CYODA_POSTGRES_ENTITY_PERIODS`
   chooses it when the schema is created or upgraded, and the default is "with".
   Without the table, the entities changed since T are found through an index on
   `last_modified`, with one probe of the history for each. The table's
   existence is the only record of the mode. A node whose setting differs from
   the database does not start, and no command changes the mode.

4. **History that breaks the properties above is refused.** The migration checks
   every entity and fails if one does not hold them, as history written before
   v0.9.0 may not. The database is then created anew.

## Consequences

Counts and counts by state, median ms, warm, measured on PostgreSQL 18 with SQL
of these shapes. "Walk" is the probe of every entity. "With" reads no version
row, except where marked:

| Data | T | walk | "with" | "without" |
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

**Positive.** A read at a recent instant is fast in both modes. With the period
table, counts and statistics by state are fast at old instants too.

**Negative / cost.**

- With the period table every commit inserts one row per version it replaces,
  about 400 bytes with its indexes, and the database needs the extension
  `btree_gist`.
- A read that returns documents joins the version in both modes, so its gain at
  an old instant is the smaller one of the "joining versions" rows.
- The index on `last_modified` adds about 0.05–0.2 ms to a write transaction and
  ends heap-only (HOT) updates of `entities`: each update adds an entry to every
  index of the table, an operator's included.
- A page of a model that holds many more deleted entities than live ones skips
  them one by one: 13–18 ms for a first page with 1,000,000 entities ever and
  5,000 live.
- Every node must be stopped for the upgrade.
- An async search still reads and stores every match.

**Neutral.** Two modes mean two statements for the changed part, and tests that
run in both. Nothing else in the plugin depends on the mode except the commit's
insert and the startup check.

## Alternatives considered

- **Probe the history of every entity.** 13.4–20.5 s at a recent instant with
  1,000,000 entities ever and 5,000 live, and 177–203 ms with 25,000 entities.
- **Two parts without a period table, for every installation.** As fast at
  recent instants, but a count at an old instant takes 13–25 ms against 2–4 ms
  with 7,500 entities per model, and 82–131 ms against 28–47 ms with 25,000. It
  is kept as the "without" mode.
- **The period table on every installation.** An installation that reads only at
  recent instants would pay for the extra row on every commit and get nothing
  for it, and one that cannot have `btree_gist` could not run at all.
- **A mode that can be switched on an installed database.** Between the switch
  and the filling of the table, and on a node that has not seen the switch, a
  version could be replaced without its period row, and a read would then miss
  an entity.
- **Probing the history when a period row is missing.** It would hide a wrong
  commit. The commit fails instead.
- **An index on `last_modified` that leads with the tenant.** PostgreSQL's own
  foreign-key check from `entity_versions` looks an entity up by tenant and id.
  For a tenant the planner has not sampled it could choose such an index and read
  all of that tenant's entities, as it can through `idx_entities_model_entity_id`.
  The index leads with the model, so it adds no further such path.
- **Repairing history from before v0.9.0.** No production database holds any.
