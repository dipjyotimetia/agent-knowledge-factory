-- Backfill the pgvector ANN table from the real[] cache (ADR 0022).
--
-- Migration 028 created knowledge_ann_embeddings empty. Vectors of dimension
-- 1536 cached in knowledge_embeddings before 028 never reached it, and they
-- were never embedded again, because "pending" is decided by the real[] cache.
-- An ANN read then could not return those sections, and the embedded count,
-- taken from the real[] cache, hid the gap.
--
-- Additive and idempotent. It copies each missing 1536-dimension row with the
-- same key, data policy and creation time. A migration role that is subject to
-- row-level security sees no rows and copies nothing: the read falls back to
-- the exact scan when the ANN index returns fewer sections than it should, so
-- those sections stay searchable.

INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding, created_at)
SELECT e.workspace_id, e.content_digest, e.model, e.model_version, e.dimension, e.data_policy, e.embedding::vector(1536), e.created_at
FROM knowledge_embeddings e
WHERE e.dimension = 1536
ON CONFLICT DO NOTHING;
