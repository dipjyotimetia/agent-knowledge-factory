-- Knowledge index: items, search index, sections and embeddings.

-- ===========================================================================
-- Knowledge index: items, search index, sections and embeddings
-- ===========================================================================

CREATE TABLE knowledge_items (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    uri TEXT NOT NULL,
    item_type TEXT NOT NULL CHECK (item_type IN ('concept', 'skill', 'data-access')),
    concept_type TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL,
    git_sha TEXT NOT NULL,
    path TEXT NOT NULL,
    status TEXT NOT NULL,
    trust_tier TEXT NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    approved BOOLEAN NOT NULL DEFAULT FALSE,
    superseded_by TEXT,
    stale BOOLEAN NOT NULL DEFAULT FALSE,
    warnings JSONB NOT NULL DEFAULT '[]'::jsonb,
    headings TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Derived from the human verification events in Git when a release is
    -- indexed. NULL means no human review is recorded.
    last_reviewed_at TIMESTAMPTZ,
    UNIQUE (workspace_id, uri, git_sha),
    -- A workspace-composite key so a section can only reference an item of its
    -- own workspace.
    CONSTRAINT knowledge_items_workspace_id_key UNIQUE (workspace_id, id)
);
-- No GIN index for the full-text and trigram operators: under FORCE ROW LEVEL
-- SECURITY they are not leakproof, so PostgreSQL never uses one on the app or
-- operator role. The service never runs them as a superuser; only
-- `kfactory search` may, when it falls back to the installer connection, with
-- the same results (ADR 0018, decision 4). A search reads the rows of one
-- revision through this index instead, which bounds the scan either way.
CREATE INDEX knowledge_items_workspace_sha_idx ON knowledge_items (workspace_id, git_sha);

-- Derived and rebuildable. Search reads this table, filtered to the workspace
-- published SHA, so a rebuild can swap the index without treating Git history
-- as lost.
CREATE TABLE knowledge_search_index (
    knowledge_item_id UUID PRIMARY KEY REFERENCES knowledge_items (id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    document tsvector NOT NULL,
    approved BOOLEAN NOT NULL,
    git_sha TEXT NOT NULL,
    status TEXT NOT NULL,
    superseded_by TEXT
);
CREATE INDEX knowledge_search_index_scope_idx ON knowledge_search_index (workspace_id, git_sha, approved);

-- One row per citable section of an item. The text is the exact byte range
-- body[byte_start:byte_end] of the item, so a citation can be checked against
-- the item. section_id is stable for the same text in the same position.
--
-- The index writes the section vector (heading A, body C) and the match vector
-- (which adds the item title A and description B) with each row, using the
-- workspace's text-search configuration (retrieval.text_search_config). No GIN
-- index is added for them: under FORCE ROW LEVEL SECURITY PostgreSQL does not
-- use one for the full-text and trigram operators on the app role, because
-- those operators are not leakproof (ADR 0018).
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
    -- The opening line of the fenced code block open at byte_start, or ''.
    -- body stays the exact bytes; a reader wraps it (sections.Wrap).
    fence text NOT NULL DEFAULT '' CHECK (octet_length(fence) <= 256),
    search_config text CHECK (search_config IS NULL OR length(search_config) BETWEEN 1 AND 63),
    search_section tsvector,
    search_document tsvector,
    PRIMARY KEY (workspace_id, knowledge_item_id, ordinal),
    FOREIGN KEY (workspace_id, knowledge_item_id) REFERENCES knowledge_items (workspace_id, id) ON DELETE CASCADE
);
-- Release pruning and the embedding purge look rows up by digest.
CREATE INDEX knowledge_sections_digest ON knowledge_sections (workspace_id, body_digest);

-- Knowledge edges of one indexed revision (ADR 0024), derived by the index
-- from the approved Git tree (internal/knowledge/graph): links between items,
-- supersession, and items that make deterministic claims about the same
-- entity. Like knowledge_sections they hang off the source item's row, so they
-- follow staging, promotion, rollback and pruning with it. The target is a URI,
-- not a row: whether it may be served is decided at read time by the same
-- visibility statement as every other read, never here. A model-proposed claim
-- never writes a row, and nothing here is read unless graph expansion is on.
CREATE TABLE knowledge_edges (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    knowledge_item_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 0 AND 9999),
    kind text NOT NULL CHECK (kind IN ('links-to', 'shares-entity', 'implements', 'reads', 'supersedes')),
    target_uri text NOT NULL CHECK (length(target_uri) BETWEEN 1 AND 1000),
    -- The section of the source item the edge was found in, or '' when the
    -- edge comes from frontmatter or a claim.
    section_id text NOT NULL DEFAULT '' CHECK (section_id = '' OR section_id ~ '^s[0-9]{1,4}-[a-f0-9]{12}$'),
    -- The section of the target a link's fragment points at, or '' when the
    -- link has none (or names no heading of the target) and for every edge
    -- that is not a link. Resolved at index time against the same tree.
    target_section_id text NOT NULL DEFAULT '' CHECK (target_section_id = '' OR target_section_id ~ '^s[0-9]{1,4}-[a-f0-9]{12}$'),
    CHECK (target_section_id = '' OR kind IN ('links-to', 'implements', 'reads')),
    -- For shares-entity: a digest of (domain, entity). Never the text.
    key_digest text NOT NULL DEFAULT '' CHECK (key_digest ~ '^[a-f0-9]{0,64}$'),
    CHECK ((kind = 'shares-entity') = (key_digest <> '')),
    PRIMARY KEY (workspace_id, knowledge_item_id, ordinal),
    FOREIGN KEY (workspace_id, knowledge_item_id) REFERENCES knowledge_items (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX knowledge_edges_target ON knowledge_edges (workspace_id, target_uri);
CREATE INDEX knowledge_edges_key ON knowledge_edges (workspace_id, key_digest) WHERE key_digest <> '';

-- A content-addressed cache of embeddings, only ever written when an operator
-- configured an embedding provider and approved the data policy for it. A row
-- is valid for one model, one model version and one dimension, and for exactly
-- the section text whose digest it carries. A new model version or a changed
-- section therefore never reads an old row. The vector is stored as real[] so
-- every dimension fits without an extension. Rows hold derived numbers, never
-- text.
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

-- The pgvector ANN store: the HNSW index for dimension 1536 (ADR 0022).
CREATE TABLE knowledge_ann_embeddings (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    model text NOT NULL CHECK (length(model) BETWEEN 1 AND 128),
    model_version text NOT NULL CHECK (length(model_version) BETWEEN 1 AND 64),
    dimension integer NOT NULL CHECK (dimension = 1536),
    data_policy text NOT NULL CHECK (length(data_policy) BETWEEN 1 AND 64),
    embedding vector(1536) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, content_digest, model, model_version)
);
CREATE INDEX knowledge_ann_embeddings_hnsw
    ON knowledge_ann_embeddings USING hnsw (embedding vector_cosine_ops);
