-- Reverse of 000021_date_order.up.sql. cyoda_epoch_millis is the function of
-- 000005_temporal_epoch_millis.up.sql, unchanged.
DROP FUNCTION cyoda_date_order(jsonb, text, boolean);
DROP FUNCTION cyoda_number_text(text);

CREATE OR REPLACE FUNCTION cyoda_epoch_millis(t text) RETURNS bigint AS $$
DECLARE
  result bigint;
BEGIN
  IF t IS NULL OR t !~ '\A\d{4}-\d{2}-\d{2}T.+(Z|[+-]\d{2}:?\d{2})\Z' THEN
    RETURN NULL;
  END IF;
  BEGIN
    result := floor(extract(epoch from t::timestamptz) * 1000)::bigint;
  -- Broad catch (vs. cyoda_try_float8's narrower exception classes): the regex
  -- above is a weaker pre-filter than float8's, so timezone/format variants
  -- that pass it can still fail the cast in more ways; NULL-on-any-failure is
  -- this function's intended total-function contract, not a specific class.
  EXCEPTION WHEN others THEN
    RETURN NULL;
  END;
  RETURN result;
END;
$$ LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE;
