-- KF-34 retrieval sections and the optional embedding cache.
--
-- Additive. Nothing here rewrites an earlier migration, changes what an
-- existing release serves or requires a PostgreSQL extension. Items indexed
-- before this migration have no section rows. Section retrieval reads such an
-- item as one bounded legacy section and labels it, so a release that predates
-- this migration stays searchable and is never silently better or worse than it
-- was. The next publication of the workspace writes real sections.

-- A workspace-composite key so a section can only reference an item of its own
-- workspace. The id is already unique, so this adds no new restriction.
ALTER TABLE knowledge_items ADD CONSTRAINT knowledge_items_workspace_id_key UNIQUE (workspace_id, id);

-- One row per citable section of an item. The text is the exact byte range
-- body[byte_start:byte_end] of the item, so a citation can be checked against
-- the item. section_id is stable for the same text in the same position.
CREATE TABLE knowledge_sections (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    knowledge_item_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 0 AND 9999),
    section_id text NOT NULL CHECK (section_id ~ '^s[0-9]{1,4}-[a-f0-9]{12}$'),
    heading_path text NOT NULL DEFAULT '' CHECK (octet_length(heading_path) <= 500),
    body text NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 16384),
    body_digest text NOT NULL CHECK (body_digest ~ '^[a-f0-9]{64}$'),
    byte_start integer NOT NULL CHECK (byte_start >= 0),
    byte_end integer NOT NULL CHECK (byte_end > byte_start),
    -- Heading words weigh more than body words. The title is added at read time.
    document tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(heading_path, '')), 'A')
        || setweight(to_tsvector('english', coalesce(body, '')), 'C')
    ) STORED,
    PRIMARY KEY (workspace_id, knowledge_item_id, ordinal),
    FOREIGN KEY (workspace_id, knowledge_item_id) REFERENCES knowledge_items (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX knowledge_sections_fts_idx ON knowledge_sections USING GIN (document);

-- A content-addressed cache of embeddings, only ever written when an operator
-- configured an embedding provider and approved the data policy for it. A row
-- is valid for one model, one model version and one dimension, and for exactly
-- the section text whose digest it carries. A new model version or a changed
-- section therefore never reads an old row. The vector is stored as real[] so
-- no extension is required. Rows hold derived numbers, never text.
CREATE TABLE knowledge_embeddings (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    model text NOT NULL CHECK (length(model) BETWEEN 1 AND 128),
    model_version text NOT NULL CHECK (length(model_version) BETWEEN 1 AND 64),
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 4096),
    -- The operator-approved data policy the text was sent under.
    data_policy text NOT NULL CHECK (length(data_policy) BETWEEN 1 AND 64),
    embedding real[] NOT NULL CHECK (cardinality(embedding) = dimension),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, content_digest, model, model_version)
);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['knowledge_sections', 'knowledge_embeddings']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
