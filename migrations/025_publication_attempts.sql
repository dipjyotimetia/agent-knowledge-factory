-- How many times a publication operation has been claimed. Transient failures
-- back off and stop after the configured maximum.
ALTER TABLE publication_operations ADD COLUMN IF NOT EXISTS attempts integer NOT NULL DEFAULT 0;
