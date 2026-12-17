-- A search job's condition is the client's, opaque to the store, and is read
-- back byte for byte (spi.SearchJob.Condition). jsonb parsed it: it refused a
-- number beyond numeric's range, which a condition may hold as an operand, and
-- rewrote the spelling of every other one. json keeps the text as given and
-- checks only that it is JSON. Nothing queries inside the column.
ALTER TABLE search_jobs ALTER COLUMN condition TYPE json USING condition::text::json;
