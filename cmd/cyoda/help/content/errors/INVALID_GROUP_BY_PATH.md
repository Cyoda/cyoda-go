---
topic: errors.INVALID_GROUP_BY_PATH
title: "INVALID_GROUP_BY_PATH — groupBy entry is not a scalar JSONPath, or holds no value to group by"
stability: stable
see_also:
  - errors
  - crud
  - errors.INVALID_AGGREGATION_FIELD
  - errors.INVALID_FIELD_PATH
---

# errors.INVALID_GROUP_BY_PATH

## NAME

INVALID_GROUP_BY_PATH — a `groupBy` entry is neither the reserved `state` token nor a JSONPath that denotes a single scalar, or it names a path that the model declares only as an object or an array, or only as null.

## SYNOPSIS

HTTP: `400` `Bad Request`. Retryable: `no`.

## DESCRIPTION

Raised by `POST /api/entity/stats/{entityName}/{modelVersion}/query`. Every `groupBy` entry other than `state` must match the wire JSONPath grammar — a required `$.` leader followed by dot-separated segments of ASCII letters, digits, `_` and `-`:

```
path    = "$." segment ( "." segment )*
segment = 1*( ALPHA / DIGIT / "_" / "-" )
```

Rejected here: a missing leader (`country` — write `$.country`), bracket-quoted property access (`$['country']`, `$.['country']`), array projections and subscripts (`$.items[*]`, `$.items[0]`; an array position cannot be grouped on at all — `$.items.0` is accepted but names a field called `0` inside `items`, not element 0), recursive descent (`$..name`), filter expressions, empty, leading, trailing or doubled dots, whitespace, quotes, and non-ASCII characters.

Array subscripts are rejected even though a `condition` `jsonPath` accepts them: a group-by dimension must resolve to one scalar, and a projection has no such value. The check runs at the API boundary before any storage backend, so a request is rejected identically whichever execution path would have served it. The message names the offending entry and the reason.

A path is checked against the model too. The answer for a well-formed path, for `groupBy` and for an aggregation `field`:

- The path is not in the model: 400 `INVALID_FIELD_PATH` for both.
- The model declares only an object or an array, or only null: 400 `INVALID_GROUP_BY_PATH` for `groupBy`, 400 `INVALID_AGGREGATION_FIELD` for an aggregation `field`.
- The model declares no numeric type (text, a date or time, a boolean): `groupBy` is accepted; an aggregation `field` is refused with 400 `INVALID_AGGREGATION_FIELD`.
- The model declares a numeric type, alone or with other types: both are accepted, and only the stored numbers are aggregated.

A path that holds a scalar on some entities and an object or an array on others declares the scalar's type, and is accepted by that type. When the node's cached copy of the model refuses a path, the server reads the model from storage once more before it answers, so a type another node has just added is seen.

A path the model declares only as an object or an array, or only as null, has no value to group by: every entity would fall into the `null` bucket. Group by a scalar sub-path instead (`$.address.country`, not `$.address`).

The token `state` is accepted in `groupBy` only, and carries no `$.` leader — it names lifecycle state, not a path. A payload field literally called `state` is written `$.state`.

## SEE ALSO

- errors
- crud
- errors.INVALID_AGGREGATION_FIELD
- errors.INVALID_FIELD_PATH
