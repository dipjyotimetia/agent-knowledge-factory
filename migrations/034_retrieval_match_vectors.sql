-- Stored match vectors for section search, and the text-search configuration
-- they were built with (ADR 0018).
--
-- Before this migration a match query built the item title and description
-- vectors with to_tsvector for every section of the release at read time. The
-- index now writes the section vector and the match vector with the section,
-- using the workspace's text-search configuration
-- (retrieval.text_search_config, default english), and search reads them.
--
-- No index is added for them: under FORCE ROW LEVEL SECURITY PostgreSQL does
-- not use a GIN index for the full-text and trigram operators on the app role,
-- because those operators are not leakproof. ADR 0018 records this.
--
-- Additive. The generated section vector (`document`, english) stays, as the
-- fallback for a row whose stored vectors are empty. Rows written before this
-- migration are backfilled below with exactly the vectors search computed for
-- them at read time, so ranking does not change. A role that is subject to
-- row-level security sees no rows here and backfills nothing: those rows stay
-- searchable through the fallback, and the next publication of the workspace
-- writes the stored vectors. The backfill rewrites every section row once.

ALTER TABLE knowledge_sections
    ADD COLUMN IF NOT EXISTS search_config text CHECK (search_config IS NULL OR length(search_config) BETWEEN 1 AND 63),
    ADD COLUMN IF NOT EXISTS search_section tsvector,
    ADD COLUMN IF NOT EXISTS search_document tsvector;

UPDATE knowledge_sections s
SET search_config = 'english',
    search_section = s.document,
    search_document = s.document
        || setweight(to_tsvector('english', ki.title), 'A')
        || setweight(to_tsvector('english', ki.description), 'B')
FROM knowledge_items ki
WHERE (ki.workspace_id, ki.id) = (s.workspace_id, s.knowledge_item_id)
  AND s.search_document IS NULL;
