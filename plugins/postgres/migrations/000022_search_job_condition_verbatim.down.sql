-- Fails for a stored condition jsonb cannot hold, such as a number beyond
-- numeric's range; delete such jobs first.
ALTER TABLE search_jobs ALTER COLUMN condition TYPE jsonb USING condition::jsonb;
