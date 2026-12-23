-- Exact number predicates. Two helpers let a query decide in SQL which stored
-- JSON numbers a declared numeric type admits.
--
-- cyoda_jsonb_numeric(v) is the stored number as numeric, or NULL for SQL NULL
-- and for every other JSON kind (string, boolean, null, object, array). It never
-- raises, so an expression over it is total and can be indexed. A JSON number
-- is read as numeric without loss; the text form is never used.
--
-- cyoda_numeric_digits(v) is the count of significant digits of v with zeros
-- stripped from both ends of its digits, 1 for zero.
--
-- Both are plain SQL with no SET clause, so the planner inlines them, and both
-- are IMMUTABLE PARALLEL SAFE, so they can appear in an expression index. The
-- bodies are written in the SQL-standard form (BEGIN ATOMIC), which resolves
-- every name when the function is created and stores the parsed body, so the
-- result does not depend on the search_path of a later caller.
CREATE FUNCTION cyoda_jsonb_numeric(v jsonb) RETURNS numeric
LANGUAGE sql IMMUTABLE PARALLEL SAFE
BEGIN ATOMIC
  SELECT CASE WHEN jsonb_typeof(v) = 'number' THEN v::numeric END;
END;

CREATE FUNCTION cyoda_numeric_digits(v numeric) RETURNS integer
LANGUAGE sql IMMUTABLE PARALLEL SAFE
BEGIN ATOMIC
  SELECT CASE WHEN v = 0 THEN 1
    ELSE length(rtrim(ltrim(replace(trim_scale(abs(v))::text, '.', ''), '0'), '0')) END;
END;

COMMENT ON FUNCTION cyoda_jsonb_numeric(jsonb) IS
  'The jsonb number as numeric; NULL for SQL NULL and every other JSON kind. Total, so usable in an expression index.';
COMMENT ON FUNCTION cyoda_numeric_digits(numeric) IS
  'Significant digits of a numeric with zeros stripped from both ends; 1 for zero.';
