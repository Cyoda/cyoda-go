---
topic: errors.INVALID_UNIQUE_KEY_DEFINITION
title: "INVALID_UNIQUE_KEY_DEFINITION — unique key definition is invalid"
stability: stable
see_also:
  - errors
  - errors.INVALID_UNIQUE_KEY
  - errors.COMPOSITE_KEY_UNSUPPORTED
---

# errors.INVALID_UNIQUE_KEY_DEFINITION

## NAME

INVALID_UNIQUE_KEY_DEFINITION — a unique key definition is invalid, or a write would give a key field a date or time type the key did not record.

## SYNOPSIS

HTTP: `422` `Unprocessable Entity`. Retryable: `no`.

## DESCRIPTION

Each unique key on a model must have a non-empty list of field paths, a unique name within the model, and field paths that resolve to existing, non-ambiguous fields in the model schema. Model administration returns this error for declaring unique keys (`PUT /api/model/{entityName}/{modelVersion}/unique-keys`) that violate one of these requirements, and for importing sample data into an `UNLOCKED` model whose merge would put an object or array at a keyed field. An entity write returns it when its schema extension would add a date or time type to a key field that the key did not record when it was defined: a key field's date and time types are fixed when the key is defined, a model that holds entities cannot gain the type (unlocking a model needs it to be empty), and once the field declares `STRING` such a value is accepted as text. A write that puts a non-scalar value in a keyed field is refused with `INVALID_UNIQUE_KEY` before it extends the model, and processor-returned data that would do so fails the transition with `400 WORKFLOW_FAILED` (`cyoda help models`).

To resolve: correct the unique key definition — ensure every key has a name, at least one field path, no duplicate key names within the model, and that all referenced field paths exist in the model schema as scalar fields — or import sample data that keeps every keyed field scalar. For a refused write, send the value as text once the field declares `STRING`, or send a value of a date or time type the key's field already has.

## SEE ALSO

- errors
- errors.INVALID_UNIQUE_KEY
- errors.COMPOSITE_KEY_UNSUPPORTED
