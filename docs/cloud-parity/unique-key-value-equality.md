# Unique keys compare values, not text — Cloud twin-alignment spec

cyoda-go defines the contract; Cyoda Cloud aligns to it.

This is a **wire-contract tightening**: two writes whose key values were
different as text but are one value by type now collide, and one write that
extended a key field's schema is now refused.

## Rule

1. **A unique key compares values as a search condition does.** A number
   compares by value (`1`, `1.0` and `1e0` are one value). A date or time
   compares by value within its type (`"2024-01-01T00:00:00Z"` and
   `"2024-01-01T01:00:00+01:00"` are one `ZONED_DATE_TIME`). Any other text
   compares by bytes. Values of different types differ: `5` and `"5"` do not
   collide. Two writes whose values are one value by this rule are a
   duplicate: `409 UNIQUE_VIOLATION` on the second commit.

2. **A key records its fields' date and time types when it is defined.** A
   write whose schema extension would add a date or time type to a key field
   that the key did not record is refused:

   | condition | response |
   |---|---|
   | a write would add a date or time type to a unique-key field after the key is defined | `422 INVALID_UNIQUE_KEY_DEFINITION` |

   The message names the key, the field and the type, and gives the remedy: a
   model that holds entities cannot gain the type (unlocking a model needs it
   to be empty); once the field declares `STRING`, such a value is accepted as
   text. The refusal applies to every write that can extend the schema:
   create, collection create and update, update, and data a processor returns.

3. **A refusal that depends on the schema is decided on a fresh read of the
   model.** When the schema check of a write refuses it against a node's cached
   schema, the node reads the model again and the refusal stands only if the
   fresh schema refuses it. A node with an out-of-date cached schema therefore
   never refuses a write the current schema accepts. This covers the refusal of
   rule 2, the non-scalar key field refusal, a change-level violation and strict
   validation. A refusal that does not depend on the schema reads nothing.

## Why

The key's claim for a date was compared as text, so one instant in two
spellings was two claims. The types a key field may hold are fixed at the key's
definition so that the claim of a value is a function of the value and the key
alone, whichever node computes it.

## Also

Outside a transaction, a current-state search whose condition is `EQUALS` on every field of a unique key — alone, or among the conditions of a top-level `AND` — finds its entities through the key's claims; the matches are the same as without the key.

Unlocking a model and changing its unique keys are done only on an idle
system; operators ensure it.

## Cloud alignment

- Compare key values by rule 1.
- Record the date and time types per key field at definition, and refuse a
  write per rule 2 with the code above.
- Decide schema-dependent refusals of a write on a fresh model read (rule 3).
