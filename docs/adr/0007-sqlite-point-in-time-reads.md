# 0007. SQLite: Point-in-Time and In-Transaction Reads

**Status:** Accepted
**Date:** 2026-12-29

## Context

A read of a model at an instant T must return every entity that existed at T,
in its version at T. On SQLite every read of a model inside a transaction is
such a read, at the instant the transaction began. Finding the latest version
of each entity by grouping the model's versions costs the model's whole
history, at any T.

The stored history has the properties [ADR 0006](0006-postgres-point-in-time-reads.md)
lists for PostgreSQL: the current row of an entity not changed since T is its
version at T, and the entity's row says when it was created and last changed.

## Decision

1. **A read at T has two parts.** One statement joins with `UNION ALL` the
   entities unchanged since T, from `entities`, and those changed since, found
   through an index on the last change, with one index lookup in
   `entity_versions` for each. The filter is applied inside each part, so the
   state index and an operator's indexes serve it in the unchanged part. The
   parts are sorted together, above both, so no index serves a sort.

2. **A page walks the model in entity-id order** and stops at the page's end.
   Its index says which entities existed at T, so the walk reads no row of an
   entity it passes over.

3. **There is no second copy of the history.** No table of periods is kept.

4. **History that breaks the properties is refused** by migration `000018`. The
   database is then created anew.

5. **Indexes that hold deleted entities hold the dates and the deleted flag as
   expressions** (`updated_at + 0`). Only the statements that spell them so can
   use them there; SQLite would otherwise prefer these indexes to those on live
   entities for other reads.

## Consequences

Median ms, warm, measured with SQL of these shapes and documents of about 1 KB.
"Old" is 30% into the history:

| Read | Data | grouping every version | two parts, or the walk |
|---|---|---|---|
| count by state, recent T | 10,000 live, 40 versions each | 133 | 3.5 |
| | 5,000 live, 200,000 deleted | 750 | 1.8 |
| count by state, old T | 10,000 live, 40 versions each | 114 | 30 |
| | 5,000 live, 200,000 created after T | 56 | 33 |
| first page, recent T | 5,000 live, 200,000 deleted | 767 | 0.5 |

**Positive.** Reads at a recent instant and inside a transaction cost the
entities at that instant. Updates cost what they did: one index of the history
is gone, and one of the entities is new.

**Negative / cost.**

- A read at an old T makes one lookup for each entity changed since, and passes
  over the index entries of entities created since, 0.1–0.3 ms per 1,000.
- A walk passes over the index entries of deleted entities: about 40 ms to the
  end of a model with 5,000 live and 200,000 deleted.

## Alternatives considered

- **An R\*Tree over the period of every replaced version.** The two old counts
  took 10 and 5 ms, but reads that return documents gained nothing and updates
  took 15–25% longer than in this design. It is a second copy of the history
  that every commit must keep correct, and every program that writes entities
  in the file would need the extension. Only the changed part would differ, so
  it can be added later.
- **Repairing history from before v0.9.0.** No production database holds any.
