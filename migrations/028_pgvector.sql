-- Phase 6. pgvector ANN store. The statements match docs/sql/pgvector.sql.
-- Number 028: 026 and 027 are the connector ACL and webhook migrations.
-- Lexical search stays the default. The real[] cache is unchanged and still
-- holds every dimension. This table is the HNSW index for dimension 1536.

CREATE EXTENSION IF NOT EXISTS vector;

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

ALTER TABLE knowledge_ann_embeddings ENABLE ROW LEVEL SECURITY;
ALTER TABLE knowledge_ann_embeddings FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON knowledge_ann_embeddings
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));

CREATE INDEX knowledge_ann_embeddings_hnsw
    ON knowledge_ann_embeddings USING hnsw (embedding vector_cosine_ops);
