-- Trigram indexes for the body arms of search. On a large database, create
-- these CONCURRENTLY before upgrading so this migration finds them and does
-- not lock writes. CREATE INDEX without CONCURRENTLY locks writes for the build.
CREATE INDEX IF NOT EXISTS knowledge_items_body_trgm_idx ON knowledge_items USING GIN (body gin_trgm_ops);
CREATE INDEX IF NOT EXISTS knowledge_sections_body_trgm_idx ON knowledge_sections USING GIN (body gin_trgm_ops);
