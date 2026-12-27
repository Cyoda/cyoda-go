-- Neither object exists in an installation without the period table. The
-- extension btree_gist stays: other objects of the database may use it.
DROP TABLE IF EXISTS entity_periods;
DROP FUNCTION IF EXISTS cyoda_model_key(text, text, text);
