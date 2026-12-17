---
topic: errors.CONDITION_TYPE_MISMATCH
title: "CONDITION_TYPE_MISMATCH — a condition operand has no type on its field that the operator applies to"
stability: stable
see_also:
  - errors
  - errors.BAD_REQUEST
  - errors.INVALID_FIELD_PATH
  - errors.VALIDATION_FAILED
  - predicates
---

# errors.CONDITION_TYPE_MISMATCH

## NAME

CONDITION_TYPE_MISMATCH — a condition's operand has no type among its field's declared types that the operator applies to.

## SYNOPSIS

HTTP: `400` `Bad Request`. Retryable: `no`.

## DESCRIPTION

An operand keeps its JSON type; no value is converted from one JSON type to another. A number has the field's numeric types, a boolean has `BOOLEAN`, and a string has the date or time type it is written in, else `STRING`, else (on `id` and `transactionId`) `UUID`. The operand must have one of the field's declared types, and the operator must apply to that type. Otherwise the condition is refused with this code; it is never answered with an empty result. `cyoda help predicates` (TYPE-DIRECTED COMPARISON) states the full rule.

Examples of conditions refused with this code:

- `EQUALS "7"` on an `INTEGER` field. `"7"` is text. Write `EQUALS 7`.
- `EQUALS 7` on a `STRING` field. `7` is a number. Write `EQUALS "7"`.
- `EQUALS "true"` on a `BOOLEAN` field. `"true"` is text. Write `EQUALS true`.
- `GREATER_THAN "2023"` on a `LOCAL_DATE` field. `"2023"` is a year. Write `GREATER_THAN "2023-12-31"`.
- `LESS_THAN "2024-01-01"` on `creationDate`. `"2024-01-01"` is a date, not a date-time with an offset. Write `"2024-01-01T00:00:00Z"`.
- `EQUALS "2024-01-01T00:00:00"` on a `ZONED_DATE_TIME` field. The date-time has no offset. Write `Z` or an offset.
- `STARTS_WITH "2024"` on a `LOCAL_DATE` field. A date is not text. Write `GREATER_OR_EQUAL "2024-01-01"` and `LESS_THAN "2025-01-01"`.
- `ICONTAINS "1"` on a `DOUBLE` field. A string operator needs a field that declares `STRING`.
- `GREATER_THAN false` on a `BOOLEAN` field. A boolean has equality only.
- `STARTS_WITH "ab"`, or any ordering or range on `id`. A UUID has equality only.
- `BETWEEN [1, "9"]` on an `INTEGER` field. The two bounds have different types.
- `EQUALS 7` on a field declared only null. The field holds no value to compare; use `IS_NULL` or `NOT_NULL`.

On a field that declares several types, an operand needs only one of them. On `[INTEGER, STRING]`, `EQUALS 42` and `EQUALS "42"` are both accepted: the first compares with the stored numbers, the second with the stored text. A positive operator never matches a stored value of another type, and a negative operator always matches a present value of another type (see `predicates`).

`IS_NULL` and `NOT_NULL` take no operand and are never refused with this code. A path the model does not declare, or an operand on a path that is only an object or an array, is `INVALID_FIELD_PATH` instead.

The response detail names the field as the request spelled it, the operator, the operand's JSON type, the operand and the field's declared types. The refusal is decided on the model as stored: when the node's cached copy of the model refuses an operand, the server reads the model from storage once more first, so a type another node has just added is seen.

Direct and async search answer this code over HTTP and gRPC (where the envelope carries `CLIENT_ERROR` and a message starting `CONDITION_TYPE_MISMATCH:`); conditional delete and the grouped-statistics `condition` (`POST /api/entity/stats/{entityName}/{modelVersion}/query`) answer it over HTTP. An async search job whose condition the model refuses when the job runs fails, on every storage backend, with this code at the start of its `failureReason`. A workflow criterion on a data field is checked when it is evaluated, and a refusal there aborts the save with `WORKFLOW_FAILED`; a criterion on a built-in field is checked at import, with `VALIDATION_FAILED`.

Correct the operand so it has a type the field declares and the operator applies to, or use an operator that applies to the field's type.

## SEE ALSO

- errors
- errors.BAD_REQUEST
- errors.INVALID_FIELD_PATH
- errors.VALIDATION_FAILED
- predicates
