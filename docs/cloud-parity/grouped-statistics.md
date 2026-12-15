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

**Bucket keys.** A `groupBy` path's key is the JSON text of the scalar it
resolves to:

| stored value | key |
|---|---|
| `true`, `false` | `"true"`, `"false"` |
| a number | the number as the entity's data returns it |
| a string | its content |
| `null`, an object, an array, absent | `null` |

So the number `5` and the string `"5"` share the bucket `"5"`.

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

1. A bucket key is the JSON text of a scalar, and `null` for everything else;
   a number and a string with the same text share a bucket.
2. Only JSON numbers are aggregated, by every operator. Text is never
   aggregated, also when it reads as a number.
3. An aggregate whose true result is a finite number is answered; one whose
   result is beyond float64 fails the request with a `5xx` and a ticket.
4. The answer does not depend on the path that computes it, apart from the
   rounding of `sum`, `avg` and `stdev`. These are float64 results whose
   rounding depends on the path (native SQL or the streamed tally) and on the
   order the rows are read in; where values cancel, the difference can exceed
   the last digit (`1e16`, `1` and `-1e16` sum to `1` or to `0`).
5. A stored number is read as the nearest float64: one nearer to `0` than to
   the smallest float64 is aggregated as `0`, and a zero result is answered
   as `0`, never `-0`.
