# Search result sorting — Cloud twin-alignment spec

This document is the contract Cyoda Cloud implements to stay aligned with
cyoda-go's search result sorting feature. cyoda-go is the authoritative
implementation; the behaviour described here is derived directly from its design
spec and implemented code.

## 1. HTTP surface

### Endpoints

```
POST /api/search/direct/{entityName}/{modelVersion}
POST /api/search/async/{entityName}/{modelVersion}
```

Both endpoints accept the same `sort` query parameter — repeatable, in
precedence order.

### Sort key grammar

```
sort = [@]path[:asc|desc]
```

- A **bare dotted path** (`price`, `address.city`) sorts by a scalar field in
  the entity data payload.
- An **`@`-prefixed name** (`@creationDate`) sorts by a meta field.
- Direction (`asc` or `desc`) is optional; it defaults to `asc`.
- Multiple `sort` parameters are accepted; their declaration order is sort
  precedence.

**Example:**

```
?sort=price:asc&sort=@creationDate:desc
```

### Sort key cap

The number of `sort` parameters per request is capped by
`CYODA_SEARCH_MAX_SORT_KEYS` (server default: `16`). Requests exceeding the cap
are rejected with `400 INVALID_FIELD_PATH`.

### Error table

| Code | Condition |
|---|---|
| 400 Bad Request — `INVALID_FIELD_PATH` | A `sort` path is absent from the locked model schema, refers to a non-scalar or array field, declares types of two kinds among number, boolean and string (for example `[LOCAL_DATE, INTEGER]` or `[INTEGER, STRING]`, which have no order), names an unknown meta field, exceeds the server's key cap, or has malformed grammar |

## 2. gRPC surface

### CloudEvent type

The `entitySearch` and `entitySnapshotSearch` unary RPCs accept an
`EntitySearchRequestJson` payload. Sort keys are passed as the `orderBy` array
field — structured, not a query-string grammar.

### `orderBy` element shape

```json
{
  "path":   "<dotted-path>",
  "source": "data" | "meta",
  "desc":   true | false
}
```

- `path` — required; a dotted scalar path (data) or a canonical meta field name
  (meta). Held to the same grammar as the HTTP `sort` key, in the shared
  resolver rather than per transport: an array projection or subscript
  (`items[*].name`, `items[0].name`) and any character outside the segment
  charset are `INVALID_FIELD_PATH`. Schema membership is not a substitute — a
  scalar leaf inside an array of objects is a recorded field, and sorting by it
  denotes no single value.
- `source` — `"data"` (default when absent) or `"meta"`.
- `desc` — `false` when absent (ascending).

Array element order is sort precedence.

### gRPC error representation

Sort-related failures surface as `Success: false`, `Error.Code: "CLIENT_ERROR"`,
`Error.Message: "INVALID_FIELD_PATH: ..."`. This follows the pre-existing
`CLIENT_ERROR` envelope convention — see entity-patch.md §4 for background.

## 3. Canonical ordering semantic

All backends (memory, sqlite, postgres, commercial) must produce **identical
ordering** for the same `sort` keys. Four canonical comparison classes exist;
the engine assigns the class from the field's declared schema type and passes it
to each backend via `OrderSpec.Kind`:

| Kind | Comparison | Schema types |
|---|---|---|
| `OrderText` | Byte order (BINARY / `COLLATE "C"` / `bytes.Compare`) | `string`, `uuid`; and a data field that declares several string-kind types (two date or time types, or a date or time type and `string`), which has no single chronological order |
| `OrderNumeric` | By the nearest IEEE-754 double (ties to even): ±Inf from 2^1024 − 2^970 in magnitude, 0 (never −0) up to 2^-1075 in magnitude; a literal of any length is read correctly rounded (`0.<100000 zeros>25e100001` is 2.5). Numbers with one nearest double tie | All numeric types (`integer`, `long`, `float`, `double`, `bigDecimal`, …) |
| `OrderBool` | `false < true` | `boolean` |
| `OrderTemporal` | Chronological at full precision, to the nanosecond, never cut to milliseconds; a `zonedDateTime` by its instant | the meta date fields (`creationDate`, `lastUpdateTime`, at the precision the store stamps and reports), and a data field whose declared types, null aside, are exactly one of `localDate`, `localDateTime`, `localTime`, `zonedDateTime`, `year`, `yearMonth`; the engine passes that type in `OrderSpec.Type` |

`OrderText` is the zero value; any backend implementation must treat an absent
`Kind` as `OrderText`.

## 4. Meta field allowlist

Only the following meta field names are accepted in sort keys:

| Name | Ordering class |
|---|---|
| `state` | `OrderText` |
| `creationDate` | `OrderTemporal` |
| `lastUpdateTime` | `OrderTemporal` |
| `transitionForLatestSave` | `OrderText` |
| `transactionId` | `OrderText` |
| `id` | `OrderText` |

Any other `@`-prefixed name returns `400 INVALID_FIELD_PATH`.

## 5. NULLS-LAST and the entity_id tiebreaker

Two rules apply to every sort, regardless of direction:

1. **NULLS-LAST** — absent or JSON-`null` values always sort after all present
   values, for both `asc` and `desc` directions.
2. **`entity_id` tiebreaker** — `entity_id` ascending, in the engine's own
   canonical entity-ID order (see `2026-08-22-async-ordering-and-list-order.md`),
   is appended as the final sort key unless the last explicit key already
   targets `entity_id`. This makes result order deterministic across
   repeated calls **on a given backend**; the canonical order itself is
   engine-specific (each in-house backend orders byte-wise; the commercial
   backend orders by its native clustering key), so the tiebreaker does
   **not** make cross-backend order identical when explicit sort keys tie.

These rules are not configurable; Cloud must apply them unconditionally.

### Values of another kind

A data field's sort class follows its declared types, so its own values are
the numbers (`OrderNumeric`), the strings (`OrderText`), the booleans
(`OrderBool`), or the strings that parse as the field's one date or time type
(`OrderTemporal`). Any other present value is of another kind; a sort meets
one only on a node whose copy of the model is not current. Every class orders
by one rule:

1. its own values, by the class's comparison;
2. then the values of another kind, grouped by JSON kind in this fixed order:
   numbers by their nearest double, strings by bytes, booleans `false` before
   `true`, then objects and arrays, which tie (the tiebreaker decides);
3. then absent and `null` values.

The groups keep their order in both directions; the requested direction
applies inside each group. Values are grouped by kind rather than ordered by
their text because no SQL backend reproduces the evaluator's text of such a
value (`1e400`, a re-serialised object).

## 6. Backend support

Search result sorting is supported by memory, sqlite, and postgres backends.
The commercial backend must implement identical ordering semantics — the
cross-backend parity suite validates sort-key consistency across backends.
