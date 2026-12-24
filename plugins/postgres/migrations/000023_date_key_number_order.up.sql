-- The keys an operator can index a data field by, one per class of value, and
-- the sort of a data field over them.
--
-- Each is IMMUTABLE PARALLEL SAFE and total: it returns a value or NULL for
-- every jsonb value and raises no error, so an index on it never fails a write
-- or a REINDEX. Each calls only functions of pg_catalog, or resolves its names
-- when it is created (BEGIN ATOMIC), so an index on it is built, rebuilt and
-- analysed under the search path PostgreSQL uses for maintenance. None has a
-- SET clause: it would keep the SQL functions from being inlined.
--
-- An index holds the results of the function it names, and PostgreSQL does not
-- rebuild it when the function changes. TestFunctions_Golden pins the results;
-- a change to them is a change to stored data, which comes with the rebuild of
-- every index that depends on the function.

-- cyoda_date_key(v, t) is the key of the stored value v as a value of the date
-- or time type t (YEAR, YEAR_MONTH, LOCAL_DATE, LOCAL_TIME, LOCAL_DATE_TIME,
-- ZONED_DATE_TIME), and NULL for anything else: a string of another type or
-- none, a number, a boolean, an object, an array, JSON null, SQL NULL. It is
-- STRICT: a NULL type gives NULL.
--
-- The key is the value's instant in nanoseconds since 1970-01-01T00:00:00Z:
-- seconds · 10^9 + nanoseconds, the instant of a ZONED_DATE_TIME, the wall
-- clock read in UTC of a type without an offset, a LOCAL_TIME on 1970-01-01.
-- The years 0000 to 9999 do not fit a bigint of nanoseconds, so it is a
-- numeric. Two spellings of one value have one key, and keys order as the
-- kernel orders values of the type.
--
-- What is a value of a type is the kernel's rule, which the casts to date and
-- timestamptz do not follow: they take other spellings, refuse the year 0000,
-- round to microseconds and depend on session settings, so PostgreSQL refuses
-- them in an index. So the string is taken apart here, and the day count is
-- integer arithmetic on the proleptic Gregorian calendar.
--
-- The patterns have no capture groups, which cost PostgreSQL's matcher many
-- times the rest of the function; a string that matches has its fields at
-- known places.
CREATE FUNCTION cyoda_date_key(v jsonb, t text) RETURNS numeric
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
  s     text;
  y     integer := 1970;
  mon   integer := 1;
  d     integer := 1;
  clock text;          -- the time of day, hour to fraction
  p     integer;       -- the place of its first colon: the hour has 1 or 2 digits
  secs  bigint := 0;
  frac  text := '';
BEGIN
  IF jsonb_typeof(v) IS DISTINCT FROM 'string' THEN
    RETURN NULL;
  END IF;
  s := v #>> '{}';

  IF t = 'ZONED_DATE_TIME' THEN
    IF s !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]+)?)?(?:Z|[+-][0-9]{2}:[0-9]{2})$' THEN
      RETURN NULL;
    END IF;
    IF right(s, 1) = 'Z' THEN
      clock := substr(s, 12, length(s) - 12);
    ELSE
      clock := substr(s, 12, length(s) - 17);
      IF left(right(s, 5), 2)::integer > 24 OR right(s, 2)::integer > 60 THEN
        RETURN NULL;
      END IF;
      -- The offset is taken off: the sign is turned.
      secs := left(right(s, 5), 2)::integer * 3600 + right(s, 2)::integer * 60;
      IF left(right(s, 6), 1) = '+' THEN
        secs := -secs;
      END IF;
    END IF;
  ELSIF t = 'LOCAL_DATE_TIME' THEN
    IF s !~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]+)?)?$' THEN
      RETURN NULL;
    END IF;
    clock := substr(s, 12);
  ELSIF t = 'LOCAL_TIME' THEN
    IF s !~ '^[0-9]{1,2}:[0-9]{2}(?::[0-9]{2}(?:[.,][0-9]+)?)?$' THEN
      RETURN NULL;
    END IF;
    clock := s;
  ELSIF NOT (t = 'LOCAL_DATE' AND s ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'
             OR t = 'YEAR_MONTH' AND s ~ '^[0-9]{4}-[0-9]{2}$'
             OR t = 'YEAR' AND s ~ '^[0-9]{4}$') THEN
    RETURN NULL;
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
      RETURN NULL;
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
      RETURN NULL;
    END IF;
    secs := secs + left(clock, p - 1)::integer * 3600 + substr(clock, p + 1, 2)::integer * 60;
    IF length(clock) > p + 2 THEN
      IF substr(clock, p + 4, 2)::integer > 59 THEN
        RETURN NULL;
      END IF;
      secs := secs + substr(clock, p + 4, 2)::integer;
      -- Nine digits of the fraction; the kernel cuts a longer one.
      frac := substr(clock, p + 7, 9);
    END IF;
  END IF;
  RETURN secs::numeric * 1000000000 + rpad(frac, 9, '0')::integer;
END;
$$;

COMMENT ON FUNCTION cyoda_date_key(jsonb, text) IS
  'Key of a stored value as a value of a date or time type: nanoseconds since 1970 of its instant; NULL for any other value. Total, indexable.';

-- cyoda_number_order(v) is the sort value the kernel gives the stored value v
-- if it is a JSON number (spi.NumberSortValue): the float8 nearest to it,
-- +Infinity from 2^1024 - 2^970 up, -Infinity from -(2^1024 - 2^970) down,
-- and 0 up to 2^-1075 in magnitude. It is NULL for anything else.
--
-- Between those bounds numeric's cast to float8 is the nearest float8; at
-- them it raises, where the kernel's value is infinite or 0, so they are
-- tested first, as numerics, which hold every stored number. 2^-1075 is half
-- the smallest subnormal: a number of no greater magnitude is nearer to 0, or
-- at the midpoint, which rounds to the even 0. Every zero is +0: numeric has
-- no negative zero, and a number that is not 0 by the bound rounds to a
-- float8 that is not 0 either.
--
-- A negative number is read as its magnitude, and the sign put back. The C
-- library's strtod, through which the cast goes, rounds some negative
-- subnormals of many digits toward 0 (musl), which it does not do for their
-- magnitude; negation of a float8 is exact.
CREATE FUNCTION cyoda_number_order(v jsonb) RETURNS float8
LANGUAGE sql IMMUTABLE PARALLEL SAFE
BEGIN ATOMIC
  SELECT CASE
    WHEN jsonb_typeof(v) IS DISTINCT FROM 'number' THEN NULL
    WHEN v::numeric >= 179769313486231580793728971405303415079934132710037826936173778980444968292764750946649017977587207096330286416692887910946555547851940402630657488671505820681908902000708383676273854845817711531764475730270069855571366959622842914819860834936475292719074168444365510704342711559699508093042880177904174497792
      THEN 'Infinity'::float8
    WHEN v::numeric <= -179769313486231580793728971405303415079934132710037826936173778980444968292764750946649017977587207096330286416692887910946555547851940402630657488671505820681908902000708383676273854845817711531764475730270069855571366959622842914819860834936475292719074168444365510704342711559699508093042880177904174497792
      THEN '-Infinity'::float8
    WHEN abs(v::numeric) <= 0.0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000024703282292062327208828439643411068618252990130716238221279284125033775363510437593264991818081799618989828234772285886546332835517796989819938739800539093906315035659515570226392290858392449105184435931802849936536152500319370457678249219365623669863658480757001585769269903706311928279558551332927834338409351978015531246597263579574622766465272827220056374006485499977096599470454020828166226237857393450736339007967761930577506740176324673600968951340535537458516661134223766678604162159680461914467291840300530057530849048765391711386591646239524912623653881879636239373280423891018672348497668235089863388587925628302755995657524455507255189313690836254779186948667994968324049705821028513185451396213837722826145437693412532098591327667236328125
      THEN 0::float8
    WHEN v::numeric < 0
      THEN -(abs(v::numeric)::float8)
    ELSE v::numeric::float8
  END;
END;

COMMENT ON FUNCTION cyoda_number_order(jsonb) IS
  'Sort value of a stored JSON number, the nearest float8 as the kernel reads it; NULL for any other value. Total, indexable.';

-- cyoda_string_key(v) is the stored value v if it is a JSON string, as text,
-- and NULL for anything else. A sort orders it COLLATE "C", by its bytes.
CREATE FUNCTION cyoda_string_key(v jsonb) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE
BEGIN ATOMIC
  SELECT CASE WHEN jsonb_typeof(v) = 'string' THEN v #>> '{}' END;
END;

COMMENT ON FUNCTION cyoda_string_key(jsonb) IS
  'A stored JSON string as text; NULL for any other value. Total, indexable.';

-- cyoda_bool_key(v) is the stored value v if it is a JSON boolean, as boolean,
-- and NULL for anything else.
CREATE FUNCTION cyoda_bool_key(v jsonb) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE
BEGIN ATOMIC
  SELECT CASE WHEN jsonb_typeof(v) = 'boolean' THEN v::boolean END;
END;

COMMENT ON FUNCTION cyoda_bool_key(jsonb) IS
  'A stored JSON boolean as boolean; NULL for any other value. Total, indexable.';

DROP FUNCTION cyoda_date_order(jsonb, text, boolean);
DROP FUNCTION cyoda_number_text(text);
