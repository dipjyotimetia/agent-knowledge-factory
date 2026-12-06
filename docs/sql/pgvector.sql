-- pgvector ANN store for knowledge section embeddings.
--
-- Applied by migrations/028_pgvector.sql. CI uses the Postgres 19 pgvector
-- image (ADR 0022). Full-text search stays the default: SEARCH_MODE is unchanged by this
-- script. The portable cache remains knowledge_embeddings.embedding (real[],
-- any dimension from 1 to 4096). This table is the ANN index for the one
-- dimension the HNSW index can hold, 1536, which is the OpenAI-compatible
-- default (text-embedding-3-small, and the dimensions parameter of Azure
-- OpenAI, Ollama and vLLM). A provider configured for another dimension keeps
-- using the real[] cache and the bounded cosine scan.
--
-- The table is workspace-scoped and row-level security is forced. The index
-- does not bypass the policy: a query still runs as the workspace role.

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
