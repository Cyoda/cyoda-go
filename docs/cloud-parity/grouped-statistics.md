# Grouped statistics: bucket keys, aggregated values, results

cyoda-go defines the contract; Cloud mirrors it.

## Behaviour

`POST /api/entity/stats/{entityName}/{modelVersion}/query` answers one way on
every backend and every execution path: a native `GROUP BY`, the streamed
tally, inside a transaction and at a point in time. The one difference allowed
is rounding. `sum`, `avg` and `stdev` are float64 results whose rounding
depends on the path that computes them (native SQL or the streamed tally) and
on the order the rows are read in. Where values cancel, the difference can
exceed the last digit: `1e16`, `1` and `-1e16` can sum to `1` or to `0`.

**Bucket keys.** A `groupBy` path's key is the stored value under its type on
the path (the type rule of `operator-semantics.md` section 1), returned in one
canonical form with its JSON type kept:

| Stored value | Grouped by | Key returned |
|---|---|---|
| a number | its value: `5`, `5.0` and `5e0` are one group; `-0` and `0` are one group | a JSON number in one spelling per value: plain notation when that adds at most 20 zeros to the significant digits (`5`, `-12.5`, `0.001`), otherwise the digits, `e` and the exponent (`1e21`, `15e299`). Exact, so it can carry more digits than a float64 |
| `true`, `false` | value | `true`, `false` |
| text (`STRING`) | exact text | the text |
| a `ZONED_DATE_TIME` | instant, to the nanosecond | ISO-8601 in UTC with `Z`, seconds always written, a fraction only as far as it has digits; an instant whose UTC year is outside 0000–9999 at the offset of the fewest whole hours that brings it inside |
| another date or time type | value, to the nanosecond | the type's ISO-8601 form, seconds always written where the type has them, a fraction only as far as it has digits |
| `null`, absent, an object or an array | — | `null` |
| the `state` token | the state name | the state name |

So the number `5` and the string `"5"` are two buckets, and two offsets of one
instant are one bucket. Round trip: for every key except `null`, `EQUALS <key>`
on the group-by path selects exactly the entities its bucket counted (on a
node whose copy of the model is current; see `cyoda help models`, SCHEMA
EXTENSION); for
`null`, `IS_NULL` selects the null and absent members, not the objects and
arrays.

**Order.** Buckets are ordered by `count` descending, then by key, dimension by
dimension: `null`, then `false`, `true`, then numbers by value, then strings.
Strings are ranked by their type on the dimension — `YEAR`, `YEAR_MONTH`,
`LOCAL_DATE`, `LOCAL_DATE_TIME`, `ZONED_DATE_TIME`, `LOCAL_TIME`, `STRING` —
and within a type by meaning: a date or time chronologically at full
precision (also across the year limits above), text and states by their bytes.
So `9` precedes `10`, and `"2024-06-01T08:00:00Z"` precedes
`"2024-06-01T08:00:00.5Z"`.

**Paths.** A `groupBy` path and an aggregation `field` are checked against the
model, on the model as stored (one refresh when the cached schema refuses):

| What the model declares at the path | `groupBy` | aggregation `field` |
|---|---|---|
| not in the schema | `400 INVALID_FIELD_PATH` | `400 INVALID_FIELD_PATH` |
| only an object or an array, or only null | `400 INVALID_GROUP_BY_PATH` | `400 INVALID_AGGREGATION_FIELD` |
| no numeric type | accepted | `400 INVALID_AGGREGATION_FIELD` |
| a numeric type and possibly others | accepted | accepted; aggregates its stored numbers only |

The default alias of an aggregation is the op, `_` and the field without its
`$.` leader: `sum_amount` for `sum` of `$.amount`.

**Aggregated values.** Every operator — `sum`, `avg`, `min`, `max`,
`stdev` — aggregates JSON numbers only. Text (numeric-looking text such as
`"7"` included), booleans, objects, arrays, `null` and absent values are
skipped, not read as zero; so is a number beyond the float64 range. A number
is read as the nearest float64, so one nearer to `0` than to the smallest
float64 (`1e-400`) is aggregated as `0`, and a subnormal (`1e-320`) as
itself. `min` and `max` are numeric; they never compare text. An aggregate
over no numbers is `null`, and `stdev` (the sample standard deviation) over
fewer than two numbers is `null`.

**Results.** An aggregate is answered whenever its true result is a finite
number, also when a running value on the way to it is not: the average of
`1e308` and `1e308` is `1e308`, and the standard deviation of `1e300` and
`2e300` is finite. A result beyond the float64 range — the sum of `1e308` and
`1e308` — has no JSON form; the request fails with `500` and a ticket, and no
bucket is returned. A value that stands in for the result (`0`, `null`, a
clamped maximum) is never answered. An aggregate that is zero is answered as
`0`, never `-0`: which of the two a `min` or `max` keeps depends on the order
the numbers are read in.

## Invariant Cloud must mirror

1. A bucket key is the stored value under its type, in one canonical form,
   and `null` for null, absent, objects and arrays. Nothing is converted
   between JSON types: `5` and `"5"` are two buckets. Numbers group by exact
   value, dates and times by value at full precision, a `ZONED_DATE_TIME` by
   instant. `EQUALS <key>` finds exactly the bucket's entities (on a node
   whose copy of the model is current).
2. Buckets are ordered by count, then by key in the order above.
3. The path table above decides `groupBy` and aggregation paths.
4. A stored value the declared types cannot key (it was written under a newer
   schema than the one the request read) is never keyed `null`. The query
   reads the model once more and runs again; if it still cannot key the
   value, the request fails with a `5xx` and a ticket.
5. Only JSON numbers are aggregated, by every operator. Text is never
   aggregated, also when it reads as a number.
6. An aggregate whose true result is a finite number is answered; one whose
   result is beyond float64 fails the request with a `5xx` and a ticket.
7. The answer does not depend on the path that computes it, apart from the
   rounding of `sum`, `avg` and `stdev`. These are float64 results whose
   rounding depends on the path (native SQL or the streamed tally) and on the
   order the rows are read in; where values cancel, the difference can exceed
   the last digit (`1e16`, `1` and `-1e16` sum to `1` or to `0`).
8. A stored number is read as the nearest float64: one nearer to `0` than to
   the smallest float64 is aggregated as `0`, and a zero result is answered
   as `0`, never `-0`.

## Cloud

Cloud has no grouped statistics by value. When it adds them, it follows this
contract: typed keys, the order above and the path table.
