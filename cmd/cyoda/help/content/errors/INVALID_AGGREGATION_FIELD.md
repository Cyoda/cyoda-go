---
topic: errors.INVALID_AGGREGATION_FIELD
title: "INVALID_AGGREGATION_FIELD — aggregation field is not a scalar JSONPath, or declares no numeric type"
stability: stable
see_also:
  - errors
  - crud
  - errors.INVALID_GROUP_BY_PATH
  - errors.INVALID_AGGREGATION_OP
---

# errors.INVALID_AGGREGATION_FIELD

## NAME

INVALID_AGGREGATION_FIELD — an aggregation's `field` is not a JSONPath that denotes a single scalar, or it declares no numeric type.

## SYNOPSIS

HTTP: `400` `Bad Request`. Retryable: `no`.

## DESCRIPTION

Raised by `POST /api/entity/stats/{entityName}/{modelVersion}/query`. An aggregation `field` obeys exactly the grammar a `groupBy` path does — a required `$.` leader followed by dot-separated segments of ASCII letters, digits, `_` and `-`, with no bracket-quoted access, array subscript or projection, recursive descent, whitespace or non-ASCII character. See `cyoda help errors INVALID_GROUP_BY_PATH` for the grammar and the rejected spellings; the message names the offending field and the reason.

The reserved token `state` is groupBy-only. There is no defined aggregate over lifecycle state, so `state` as an aggregation `field` is just an identifier missing its `$.` leader and is rejected here.

An aggregation `field` is checked against the model too. The answer for a well-formed path, for `groupBy` and for an aggregation `field`:

- The path is not in the model: 400 `INVALID_FIELD_PATH` for both.
- The model declares only an object or an array, or only null: 400 `INVALID_GROUP_BY_PATH` for `groupBy`, 400 `INVALID_AGGREGATION_FIELD` for an aggregation `field`.
- The model declares no numeric type (text, a date or time, a boolean): `groupBy` is accepted; an aggregation `field` is refused with 400 `INVALID_AGGREGATION_FIELD`.
- The model declares a numeric type, alone or with other types: both are accepted, and only the stored numbers are aggregated.

A path that holds a scalar on some entities and an object or an array on others declares the scalar's type, and is accepted by that type. When the node's cached copy of the model refuses a path, the server reads the model from storage once more before it answers, so a type another node has just added is seen.

Every operator aggregates JSON numbers only, so a `field` that declares no numeric type has nothing to aggregate and is refused. On a `field` that declares a numeric type and other types, an entity whose value is absent or is not a JSON number (text that reads as a number included) is not an error: it is skipped for that aggregation, and a bucket with no JSON number reports `null`.

## SEE ALSO

- errors
- crud
- errors.INVALID_GROUP_BY_PATH
- errors.INVALID_AGGREGATION_OP
