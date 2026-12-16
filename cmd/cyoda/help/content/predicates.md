---
topic: predicates
title: "predicates — search & criteria condition semantics"
stability: stable
see_also:
  - search
  - workflows
  - errors.CONDITION_TYPE_MISMATCH
  - errors.INVALID_FIELD_PATH
  - errors.INVALID_CONDITION
---

# predicates

## NAME

predicates — operator catalog and evaluation semantics for the `Condition` DSL used by search (`cyoda help search`) and workflow/transition criteria (`cyoda help workflows`). Both consume the same kernel, so everything here applies identically to both.

## OPERATORS

**Unary** (test presence, no operand type constraint):

- `IS_NULL` — the leaf is absent or JSON `null`.
- `NOT_NULL` — the leaf is present and non-null.

**Range** (operand is a two-element `[low, high]` array):

- `BETWEEN` — exclusive bounds.
- `BETWEEN_INCLUSIVE` — inclusive bounds.

**Binary — comparison** (same-type `compareTo`):

- `EQUALS`, `NOT_EQUAL`, `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL`.

**Binary — string** (case-sensitive; `I*`/`INOT_*` fold both sides):

- `CONTAINS`, `STARTS_WITH`, `ENDS_WITH`, and their `NOT_*` inverses.
- `IEQUALS` (case-insensitive equals), `INOT_EQUAL` (case-insensitive not-equal).
- `ICONTAINS`/`INOT_CONTAINS`, `ISTARTS_WITH`/`INOT_STARTS_WITH`, `IENDS_WITH`/`INOT_ENDS_WITH`.

**Binary — pattern:**

- `LIKE` — anchored glob, see LIKE GRAMMAR below.
- `MATCHES_PATTERN` — anchored regular expression, see MATCHES_PATTERN below.

**Not supported:** `IS_CHANGED`/`IS_UNCHANGED` are change-generation operators, not search predicates — cyoda-go does not implement them.

## GROUP OPERATORS

`AND`, `OR`, and `NOT` combine conditions (`GroupCondition`, see `cyoda help search`). `NOT` takes **exactly one** child condition — `NOT(c)` is true exactly when `c` is false — and is never rewritten by De Morgan into a leaf's negative twin: `NOT(EQUALS)` is not `NOT_EQUAL`, and `NOT(IS_NULL)` is not `NOT_NULL`. Over a wildcard path `NOT` is a universal quantifier where the leaf beneath it is existential — `NOT($.tags[*] EQUALS "red")` means no element equals `"red"`, a different question from `$.tags[*] NOT_EQUAL "red"` (some element differs). See `cyoda help search` for the full contract, including the one-condition rule and the absent-field/presence-test asymmetries.

## TYPE-DIRECTED COMPARISON

Every field has one or more **declared types**: the types the model records for it (see `cyoda help models`). A field can declare more than one, for example `[INTEGER, STRING]` when some entities hold a number there and others hold text. A built-in field has one fixed type: `state` and `transitionForLatestSave` (alias `previousTransition`) are `STRING`, `id` and `transactionId` are `UUID`, and `creationDate` and `lastUpdateTime` are `ZONED_DATE_TIME`.

**An operand keeps its JSON type.** No value is converted from one JSON type to another, in either direction. An operand has a type on its field by this rule:

- A JSON number has every numeric type the field declares.
- A JSON boolean has `BOOLEAN`, if the field declares it.
- A JSON string has the date or time type it is written in, if the field declares that type. Otherwise it has `STRING`, if the field declares it. Otherwise, on `id` and `transactionId`, it has `UUID` when it is a UUID written as 36 characters with hyphens, in upper or lower case.

A stored string has its type by the same rule. So the string `"7"` is text and the number `7` is a number: `EQUALS "7"` on a number field is refused, and so are `EQUALS 7` on a text field and `EQUALS "true"` on a boolean field. On a field declared `[LOCAL_DATE, STRING]`, `"2024-06-01"` is a date and `"hello"` is text.

**Dates and times are strict.** There are six date and time types: `YEAR` (`"2024"`), `YEAR_MONTH` (`"2024-06"`), `LOCAL_DATE` (`"2024-06-01"`), `LOCAL_DATE_TIME` (`"2024-06-01T10:00:00"`, no offset), `ZONED_DATE_TIME` (`"2024-06-01T10:00:00Z"`, or with an offset such as `+02:00`) and `LOCAL_TIME` (`"10:00:00"`). The seconds can be left out, and a fraction of a second can be written. An operand must be written in the format of a type the field declares. It is never moved to the start of a period, and a date-time without an offset is never read as UTC:

- On a `LOCAL_DATE` field, `GREATER_THAN "2023"` is refused, because `"2023"` is a year. Write `GREATER_THAN "2023-12-31"`.
- On `creationDate`, `"2024-01-01T00:00:00"`, `"2024-01-01"` and `"2024"` are refused. Write `"2024-01-01T00:00:00Z"`.
- On a `LOCAL_DATE_TIME` field, an operand with an offset is refused.
- On a field that also declares `STRING`, a string in the format of a date or time type the field does not declare is text. On `[ZONED_DATE_TIME, STRING]`, `"2024-01"` is text.

**Dates and times compare at full precision.** A value is compared exactly as it is written, to the nanosecond. It is never cut to milliseconds, so two values that differ only in the ninth digit after the point are different. Digits finer than a nanosecond (the tenth digit after the point and beyond) are dropped. A `ZONED_DATE_TIME` compares by its instant, so `"2024-01-01T01:00:00+01:00"` equals `"2024-01-01T00:00:00Z"`. `creationDate` and `lastUpdateTime` compare as the entity's metadata reports them: an operand one microsecond after an entity's `creationDate` does not equal it.

**An operator must apply to the operand's type.**

- `EQUALS` and `NOT_EQUAL` apply to every type.
- `GREATER_THAN`, `GREATER_OR_EQUAL`, `LESS_THAN`, `LESS_OR_EQUAL`, `BETWEEN` and `BETWEEN_INCLUSIVE` apply to numbers, `STRING` and each date and time type.
- `CONTAINS`, `STARTS_WITH`, `ENDS_WITH`, their `NOT_*` forms, `LIKE`, `MATCHES_PATTERN`, `IEQUALS`, `INOT_EQUAL`, `ICONTAINS`, `ISTARTS_WITH`, `IENDS_WITH` and their `INOT_*` forms apply to a string operand, on a field that declares `STRING`.
- `IS_NULL` and `NOT_NULL` apply to every field. They take no operand.

More rules:

- A boolean and a UUID have equality only: `GREATER_THAN false` on a `BOOLEAN` field and `GREATER_THAN` on `id` are refused.
- A date, a time or a UUID is not text, although JSON writes it as a string. `STARTS_WITH "2024"` on a `LOCAL_DATE` field is refused. Write `GREATER_OR_EQUAL "2024-01-01"` and `LESS_THAN "2025-01-01"`.
- The operand of a string or pattern operator is a fragment or a pattern, not a value, so any string is accepted: `CONTAINS "2024"` is accepted on every field that declares `STRING`.
- The two bounds of a range have one type. On `[LOCAL_DATE, STRING]`, `["2024-01-01", "2024-12-31"]` is a range of dates and `["2024-01-01", "zzz"]` is refused.
- A field that declares no type but null takes no operand. Only `IS_NULL` and `NOT_NULL` apply to it.

Everything else is refused with `400 CONDITION_TYPE_MISMATCH`. It is never answered with an empty result.

**A positive operator compares the operand only with stored values of the operand's type.** Numbers compare by value, exactly: not as `float64`, and correctly beyond 2^53. Text compares by its bytes. A date or time compares with stored values of the same type, by value. A UUID compares by value, so the same UUID in upper case is equal. A stored value of another type, or one that has no type on the field, does not match a positive operator. On `[INTEGER, STRING]`, `EQUALS 42` sees only the stored numbers and `EQUALS "42"` sees only the stored text.

**A negative operator is the complement of its positive twin over present values.** `NOT_EQUAL`, `NOT_CONTAINS`, `NOT_STARTS_WITH`, `NOT_ENDS_WITH`, `INOT_EQUAL` and the other `INOT_*` operators match a present value exactly when the positive operator does not. This includes a present value of another type. For example, a field declared `[ZONED_DATE_TIME, STRING]` holds `"2024-01-01T00:00:00Z"` on one entity, `"x2024"` on a second and `"abc"` on a third:

- `CONTAINS "2024"` matches `"x2024"`.
- `NOT_CONTAINS "2024"` matches `"2024-01-01T00:00:00Z"` and `"abc"`.
- `GREATER_THAN "b"` matches `"x2024"`.
- `EQUALS "2024-01-01T01:00:00+01:00"` matches `"2024-01-01T00:00:00Z"`.

`NOT_CONTAINS "2024"` returns the date-time, although its text contains `2024`, because a date-time is not text.

Inside the numeric types an operand keeps its value. On an `INTEGER` field `EQUALS 12.5` matches nothing, and `NOT_EQUAL 12.5` matches every entity that holds a number there, because no integer equals `12.5`. PostgreSQL gives the same answer for `5::int <> 12.5`. This is an answer about the entity, not a refusal.

A null or absent value matches no operator that takes an operand, positive or negative (see NULL SEMANTICS below).

## NULL SEMANTICS

A missing (absent) or JSON-`null` leaf **never matches any binary operator — including negatives**. `NOT_EQUAL`, `NOT_CONTAINS`, `INOT_*`, and every other negated op are **null-guarded to non-match**, not `!positive` — a null/absent field does not satisfy a negative condition just because it fails the positive one. `IS_NULL` / `NOT_NULL` are the only operators that test presence directly. An empty value of a built-in field is absent too: while a create runs, a criterion sees no `transitionForLatestSave`, so `IS_NULL` matches it and `EQUALS ""` does not.

**`NOT` is not a binary operator and is not subject to this guard.** `NOT` sits outside the operator it wraps and inverts whatever two-valued answer that operator gives, including a null-guarded non-match: on an entity missing `x`, `NOT($.x EQUALS "A")` **matches** even though both `$.x EQUALS "A"` and `$.x NOT_EQUAL "A"` do not. See `cyoda help search` for the full `NOT` contract.

**`NOT_EQUAL x` and `NOT(EQUALS x)` are not the same.** They differ in two ways. When the path reaches no present value (absent, `null`, `[]`, an array of nulls, or no array under `[*]`), `NOT_EQUAL "x"` is false and `NOT(EQUALS "x")` is true. When a `[*]` path reaches one value equal to `"x"` and another that differs (`$.a[*]` over `["x", "y"]`), `NOT_EQUAL "x"` is true and `NOT(EQUALS "x")` is false. On every other value they agree, also on a present value of another type, where both are true.

## LIKE GRAMMAR

`LIKE` is a glob matched directly — not translated into a regular expression, so
no regex metacharacter has any meaning in a `LIKE` operand. Only these three
characters are special:

- `%` — matches any sequence of characters, including empty and including newlines.
- `_` — matches exactly one character (one UTF-8 rune, not one byte), including a newline.
- `\` — escapes the character after it to its literal form. It escapes **any**
  character, not only `%`, `_` and `\`: `\a` matches a literal `a`, and `\\`
  matches a single backslash.

The match is **whole-string anchored** (the entire stored value must match, not a
substring) and **case-sensitive**. Everything outside the three characters above
is literal text compared bytewise, so an operand carrying invalid UTF-8 matches
the byte-identical stored value rather than being transcoded.

A pattern that ends with an unpaired `\` has nothing to escape and is invalid.
The request is rejected — see VALIDATION below. Use `\\` for a literal trailing
backslash.

## MATCHES_PATTERN

`MATCHES_PATTERN` compiles the operand as a Go RE2 regular expression, whole-string anchored (equivalent to Java's `Pattern.matches`), case-sensitive. RE2 and the Java regex dialect diverge on some constructs (e.g. backreferences, some lookaround); this is an accepted, bounded divergence — not reconciled.

The operand must parse **on its own** as well as compile anchored. Anchoring wraps it as `\A(?:operand)\z`, and that wrapper's own parentheses can rebalance a body whose parens are unmatched: `)|(` would become an alternation matching every stored value. Requiring a standalone parse keeps that family unrepresentable, so an accepted pattern never matches more than it says.

## VALIDATION

Validation runs when the request arrives, against the target model. The codes below are search's. A workflow or transition criterion gets the same checks: the checks that need no model run at import and surface as `400 VALIDATION_FAILED` (see `workflows`); they include the type of an operand on a built-in field (`state EQUALS 5` is refused at import). The checks against a data field's declared types run when the criterion is evaluated, and a failure there aborts and rolls back the save that triggered it (`400 WORKFLOW_FAILED`).

- `400 CONDITION_TYPE_MISMATCH` — the operand has no type on the field that the operator applies to (see TYPE-DIRECTED COMPARISON above). For example: a quoted number on a number field (`EQUALS "7"`), a number on a text field, a quoted boolean, a date in the format of a type the field does not declare (`"2023"` on a `LOCAL_DATE` field), a string or pattern operator on a field that does not declare `STRING`, an ordering or range operator on a boolean or a UUID, range bounds of two types, and any operand on a field that declares no type but null. `IS_NULL`/`NOT_NULL` take no operand and are never refused for a type. The detail names the field, the operator, the operand's JSON type and the field's declared types.
- `400 INVALID_FIELD_PATH` — the field path is unknown to the model, **or** it names a container path with no scalar form: a bare object path, or a `[*]` path over an array whose elements are only ever objects. A scalar operator cannot compare against structure — navigate to a scalar leaf sub-path instead. (A path observed as both a container and a scalar across entities — a field, or an array's elements, holding a plain value on some entities and an object on others — remains searchable via its scalar branch; see `cyoda help search`.) `IS_NULL`/`NOT_NULL` are exempt from the container-path rejection since they test presence, not a value.
- `400 INVALID_CONDITION` — `operatorType` is missing or names no operator in the catalog above, the operand is missing or `null` on an operator that takes one (every operator except `IS_NULL` and `NOT_NULL`), a range operator's value is not a two-element array of two non-null scalar bounds, the operand is an array on an operator other than `BETWEEN`/`BETWEEN_INCLUSIVE`, the operand is an object/complex value, a number operand on a number field is too large to read (`1e99999999999`), a `LIKE`/`MATCHES_PATTERN` operand is not a valid pattern, an `array` clause has no `operatorType` or tests no position (`values` missing, empty or all `null`), or the condition tests more than 10,000 entries (an `array` clause counts one per entry in `values`, `null` entries included; a `function` clause in a criterion counts one plus the entries of its pre-check; every other clause counts one). Pattern operands are checked against the same derivation the evaluator uses, so anything accepted here evaluates everywhere — on both the sync and async paths, and on every backend. This is the code on every search-shaped surface (sync and async search, grouped statistics, conditional delete); workflow import refuses the same conditions with `400 VALIDATION_FAILED`, except a too-large number on a data field, which a criterion meets when it is evaluated (`400 WORKFLOW_FAILED`). No surface lets an unknown operator fall through to the coarser `400 BAD_REQUEST`.

## SEE ALSO

- search
- workflows
- errors.CONDITION_TYPE_MISMATCH
- errors.INVALID_FIELD_PATH
- errors.INVALID_CONDITION
