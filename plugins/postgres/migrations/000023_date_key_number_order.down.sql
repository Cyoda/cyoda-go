-- Reverse of 000023_date_key_number_order.up.sql. cyoda_number_text and
-- cyoda_date_order are the functions of 000021_date_order.up.sql, unchanged.
DROP FUNCTION cyoda_bool_key(jsonb);
DROP FUNCTION cyoda_string_key(jsonb);
DROP FUNCTION cyoda_number_order(jsonb);
DROP FUNCTION cyoda_date_key(jsonb, text);

-- The kernel's text of a stored number, whose JSON text s is as jsonb writes it,
-- without an exponent: a whole number's own digits, and for any other number
-- the shortest decimal that its float64 reads back from, written out. Beyond
-- float64 that is +Inf or -Inf, and below it 0 or -0.
--
-- PostgreSQL's text of a float8 is that decimal but for one case. Where a
-- decimal with fewer digits lies halfway to the next float8 and still reads as
-- this one, PostgreSQL keeps the longer text and the kernel takes the shorter.
-- It has a digit less at the least, so it is one of the two neighbours tried
-- here. The setting is the function's own: below 1 the text is rounded.
CREATE FUNCTION cyoda_number_text(s text) RETURNS text
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE SET extra_float_digits = 1 AS $$
DECLARE
  f       float8;
  n       numeric;
  place   integer;  -- the decimal place of the last digit of n that is not 0
  shorter numeric;
BEGIN
  IF s ~ '^-?[0-9]+$' THEN
    RETURN s;
  END IF;
  f := cyoda_try_float8(s);
  IF f IS NULL THEN
    RETURN CASE WHEN s LIKE '-%' THEN '-' WHEN abs(s::numeric) > 1 THEN '+' ELSE '' END
           || CASE WHEN abs(s::numeric) > 1 THEN 'Inf' ELSE '0' END;
  ELSIF f = 0 THEN
    RETURN '0';
  END IF;
  n := trim_scale(f::text::numeric);
  place := CASE WHEN scale(n) > 0 THEN scale(n) ELSE length(rtrim(n::text, '0')) - length(n::text) END;
  shorter := trunc(n, place - 1);
  IF cyoda_try_float8(shorter::text) = f THEN
    RETURN trim_scale(shorter)::text;
  END IF;
  shorter := shorter + sign(n) * ('1e' || 1 - place)::numeric;
  IF cyoda_try_float8(shorter::text) = f THEN
    RETURN trim_scale(shorter)::text;
  END IF;
  RETURN n::text;
END;
$$;

COMMENT ON FUNCTION cyoda_number_text(text) IS
  'The text the filter kernel gives a stored number.';

-- The sort key of a data field that holds dates or times, at full precision.
--
-- cyoda_date_order(v, t, descending) is a text that sorts, as COLLATE "C" in
-- the direction descending says, as the kernel sorts the stored value v on a
-- field of the date or time type t (YEAR, YEAR_MONTH, LOCAL_DATE, LOCAL_TIME,
-- LOCAL_DATE_TIME, ZONED_DATE_TIME):
--
--   - a string that is a value of the type is a class character, its seconds
--     since 1970 (UTC, or the wall clock of a type without an offset) plus
--     10^12 in 13 digits, and 9 digits of its fraction;
--   - any other value is the other class character and the kernel's text of it,
--     for a number cyoda_number_text. These sort after the dates in both
--     directions, so the class characters are exchanged when descending;
--   - SQL NULL and JSON null have the key NULL.
--
-- Two spellings of one value have one key. What is a value of a type is the
-- kernel's rule, which the casts to date and timestamptz do not follow: they
-- take other spellings, refuse the year 0000, round to microseconds and depend
-- on session settings. So the string is taken apart here, and the day count is
-- integer arithmetic on the proleptic Gregorian calendar. No value raises an
-- error.
--
-- A sort calls this once per row. The patterns have no capture groups, which
-- cost PostgreSQL's matcher many times the rest of the function; a string that
-- matches has its fields at known places.
CREATE FUNCTION cyoda_date_order(v jsonb, t text, descending boolean) RETURNS text
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE
  s     text := v #>> '{}';
  other text := CASE WHEN descending THEN '0' ELSE '1' END;  -- the class of no date
  y     integer := 1970;
  mon   integer := 1;
  d     integer := 1;
  clock text;          -- the time of day, hour to fraction
  p     integer;       -- the place of its first colon: the hour has 1 or 2 digits
  secs  bigint := 0;
  frac  text := '';
BEGIN
  IF s IS NULL THEN
    RETURN NULL;
  END IF;
  IF jsonb_typeof(v) = 'number' THEN
    RETURN other || cyoda_number_text(s);
  ELSIF jsonb_typeof(v) <> 'string' THEN
    RETURN other || s;
  END IF;

  IF t = 'ZONED_DATE_TIME' THEN
    IF s !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]+)?)?(?:Z|[+-][0-9]{2}:[0-9]{2})$' THEN
      RETURN other || s;
    END IF;
    IF right(s, 1) = 'Z' THEN
      clock := substr(s, 12, length(s) - 12);
    ELSE
      clock := substr(s, 12, length(s) - 17);
      IF left(right(s, 5), 2)::integer > 24 OR right(s, 2)::integer > 60 THEN
        RETURN other || s;
      END IF;
      -- The offset is taken off: the sign is turned.
      secs := left(right(s, 5), 2)::integer * 3600 + right(s, 2)::integer * 60;
      IF left(right(s, 6), 1) = '+' THEN
        secs := -secs;
      END IF;
    END IF;
  ELSIF t = 'LOCAL_DATE_TIME' THEN
    IF s !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]+)?)?$' THEN
      RETURN other || s;
    END IF;
    clock := substr(s, 12);
  ELSIF t = 'LOCAL_TIME' THEN
    IF s !~ '^[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]+)?)?$' THEN
      RETURN other || s;
    END IF;
    clock := s;
  ELSIF NOT (t = 'LOCAL_DATE' AND s ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'
             OR t = 'YEAR_MONTH' AND s ~ '^[0-9]{4}-[0-9]{2}$'
             OR t = 'YEAR' AND s ~ '^[0-9]{4}$') THEN
    RETURN other || s;
  END IF;

  IF t <> 'LOCAL_TIME' THEN
    y := left(s, 4)::integer;
    IF t <> 'YEAR' THEN
      mon := substr(s, 6, 2)::integer;
      IF t <> 'YEAR_MONTH' THEN
        d := substr(s, 9, 2)::integer;
      END IF;
    END IF;
    IF mon NOT BETWEEN 1 AND 12 OR d < 1 OR d > 28 AND d >
         (CASE WHEN mon IN (4, 6, 9, 11) THEN 30
               WHEN mon <> 2 THEN 31
               WHEN y % 4 = 0 AND (y % 100 <> 0 OR y % 400 = 0) THEN 29
               ELSE 28 END) THEN
      RETURN other || s;
    END IF;
    -- Days since 1970-01-01. The year starts in March, so that the leap day is
    -- its last, and is counted from 400 years before 0000-03-01, so that every
    -- division is of a positive number. 719468 days lie between 0000-03-01 and
    -- 1970-01-01, and 146097 in 400 years.
    y := y + 400 - CASE WHEN mon <= 2 THEN 1 ELSE 0 END;
    secs := secs + 86400::bigint * (365 * y + y / 4 - y / 100 + y / 400
              + (153 * ((mon + 9) % 12) + 2) / 5 + d - 1 - 719468 - 146097);
  END IF;

  IF clock IS NOT NULL THEN
    p := strpos(clock, ':');
    IF left(clock, p - 1)::integer > 23 OR substr(clock, p + 1, 2)::integer > 59 THEN
      RETURN other || s;
    END IF;
    secs := secs + left(clock, p - 1)::integer * 3600 + substr(clock, p + 1, 2)::integer * 60;
    IF length(clock) > p + 2 THEN
      IF substr(clock, p + 4, 2)::integer > 59 THEN
        RETURN other || s;
      END IF;
      secs := secs + substr(clock, p + 4, 2)::integer;
      frac := substr(clock, p + 7, 9);
    END IF;
  END IF;
  RETURN CASE WHEN descending THEN '1' ELSE '0' END
         || lpad((secs + 1000000000000)::text, 13, '0') || rpad(frac, 9, '0');
END;
$$;

COMMENT ON FUNCTION cyoda_date_order(jsonb, text, boolean) IS
  'Sort key (COLLATE "C") of a stored value on a field of a date or time type, at full precision; other values after the dates. Total.';
