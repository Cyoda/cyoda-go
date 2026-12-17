---
topic: errors.INVALID_FIELD_PATH
title: "INVALID_FIELD_PATH — search condition references unknown field path"
stability: stable
see_also:
  - errors
  - errors.BAD_REQUEST
  - errors.CONDITION_TYPE_MISMATCH
  - search
---

# errors.INVALID_FIELD_PATH

## NAME

INVALID_FIELD_PATH — a condition's `jsonPath`, or a sort key, is not valid JSON Path syntax, or names a field absent from the target model's locked schema.

## SYNOPSIS

HTTP: `400` `Bad Request`. Retryable: `no` (unless the model is then extended — by an entity write its `changeLevel` permits, or by re-import while it is unlocked; the request is then valid against the extended schema).

## DESCRIPTION

Three checks emit this code.

**1. Syntax.** A condition's `jsonPath` is JSON Path nomenclature, so the `$.` leader is required:

```
jsonPath  = "$." segment ( "." segment )*
segment   = name subscript*
name      = 1*( ALPHA / DIGIT / "_" / "-" )   ; ASCII only
subscript = "[" ( "*" / 1*DIGIT ) "]"          ; the digit run must fit a signed 32-bit integer
```

`$.amount` and `$.address.city` are paths. A bare `amount` is **not** one and is rejected — it is not a tolerated alias. So are an empty path, an empty or trailing segment (`$..a`, `$.a.`), bracket-quoted property access (`$['x']`, `$.['x']`, `$.a["b"]` — use dotted access instead), and any character outside the segment set.

A **well-formed** array subscript — the wildcard `[*]` or a non-negative index `[0]` — is valid JSON Path and is **accepted** (`$.tags[*].name`, `$.arr[0]`, `$.matrix[*][*]`, `$.orders[*].lines[*].sku`). A positional index pushes into the storage query on a backend that supports it. A wildcard is never pushed: it is evaluated by re-checking the candidate rows. Results are identical either way.

Any other bracket spelling is rejected with this code: an unclosed or unmatched bracket (`$.a[`, `$.a[0`, `$.a]`), a subscript with no field name before it (`$.[0]`), an empty subscript (`$.a[]`), a negative or signed index (`$.a[-1]`, `$.a[+1]`), a slice (`$.a[0:2]`), a union (`$.a[0,1]`), a filter expression (`$.a[?(@.x)]`), and whitespace inside one (`$.a[ 0]`). A positional index must also fit a signed 32-bit integer: `2147483647` is the largest accepted, and a wider digit run (`$.a[2147483648]`) is rejected with this code rather than truncated or wrapped — no entity array is long enough for such an index to address a real position. Characters after a well-formed subscript are checked too — `$.a[0]b`, `$.a[0];DROP` and `$.a[*]..b` are all rejected. A workflow or transition criterion is held to the same grammar and is rejected at import with `400 VALIDATION_FAILED`.

An `array` clause's path has two more rules. It must end in `[*]`: a bare path (`$.tags`) addresses the array, not its elements. It must contain no other `[*]`: one clause tests the positions of one array, so `$.orders[*].lines[*]` is rejected. To test one inner array, index the outer array: `$.orders[0].lines[*]`.

This check is syntactic and runs on every search-shaped surface regardless of whether a schema is loaded: `/search` (sync and async), conditional delete, and the `condition` of a grouped-statistics query.

**2. Schema.** Before executing a search, the server validates that every data-field path referenced by the condition (e.g. `$.price`, `$.profile.email`) resolves against the target model's locked schema. Lifecycle paths (`state`, `previousTransition`, etc.) bypass this check.

A path that is a **pure container** — a known structural interior with substructure (an object with child fields) but no scalar observation of its own — is also rejected this way when compared with a scalar operator: a container has no scalar value to compare against, so the client must navigate to a leaf sub-path. `IS_NULL`/`NOT_NULL` are exempt (they test presence, not a value) and remain valid on a container path. A path observed as **both** an object and a bare scalar across different entities is not a pure container — it is searchable via its scalar type, and the object-valued entities remain reachable through their child leaves.

A path ending in `[*]` addresses the array's **elements**, so the same rule applies to them: an array of scalars (`$.tags[*]`) and an array whose elements were also observed as bare scalars are comparable, while an array of **pure objects** (`$.items[*]`) is a container — write `$.items[*].sku`.

If any referenced path is unknown, the server reads the model from storage once more, bypassing its cached copy: the model may have been extended since this node cached it, for example by a write that another node served and whose cache invalidation broadcast has not arrived yet. If the path is still unknown after that one read, the request is rejected with HTTP 400 and `errorCode: "INVALID_FIELD_PATH"`. A refusal is not remembered: the next request checks again. The response detail names every offending path so clients can correct the request without round-tripping to the support team.

A condition referencing an unrecognized lifecycle/meta filter field (not one of the known `state`, `creationDate`, `lastUpdateTime`, `transitionForLatestSave`/`previousTransition`, `transactionId`, `id` fields) is rejected the same way, on `/search`, conditional delete and the grouped-statistics endpoint (`POST /api/entity/stats/{entityName}/{modelVersion}/query`). Grouped statistics checks its `condition` paths, its `groupBy` paths and its aggregation `field`s against the schema too: a path the model does not declare is this code.

Programmatic clients should branch on `errorCode == "INVALID_FIELD_PATH"` (not on HTTP 400) to distinguish unknown-field-path errors from other 400s such as `BAD_REQUEST` (malformed JSON) or `CONDITION_TYPE_MISMATCH` (an operand that has no type on the field that the operator applies to).

Common causes:

- The `$.` leader is missing (`amount` instead of `$.amount`).
- Bracket-quoted access (`$['amount']`) instead of dotted access (`$.amount`).
- An `array` clause whose path does not end in `[*]`, or has a `[*]` before the trailing one.
- The condition references a field that has not been declared in the model schema.
- The model has been re-imported with a different shape and the client's condition uses an old field name.
- The path is misspelled (e.g. `$.Name` vs `$.name`).

To resolve: write the path as JSON Path with the `$.` leader, then verify the field against the model's schema (`GET /api/model/.../export`), or extend the model schema and re-lock it before retrying.

The same grammar applies to a grouped-statistics `groupBy` entry and aggregation `field`, but a grammar fault there reports `INVALID_GROUP_BY_PATH` / `INVALID_AGGREGATION_FIELD` instead, and those also reject array subscripts (a group key must be a single scalar). A well-formed `groupBy` path or aggregation `field` that the model does not declare is this code. The reserved `groupBy` token `state` is a token, not a path, and needs no leader.

**3. Sort paths.** A sort key — the HTTP `sort` query parameter or a gRPC `orderBy.path` — reports this code too, and is held to the grammar above with one addition and one relaxation. It **rejects array subscripts and projections** (`items[*].name`, `items[0].name`), for the same reason a `groupBy` entry does: an ordering needs a single scalar, and a projection denotes none. Schema membership is not a substitute — a scalar leaf inside an array of objects is a recorded field. And the `$.` leader is **optional** on a sort key: `price` and `$.price` are both accepted, since a bare dotted path is the parameter's own spelling. Sort keys are also rejected with this code when the path is absent from the locked schema, names an array field, names an unknown meta field, duplicates another key, or exceeds `CYODA_SEARCH_MAX_SORT_KEYS`.

## SEE ALSO

- errors
- errors.BAD_REQUEST
- errors.CONDITION_TYPE_MISMATCH
- search
