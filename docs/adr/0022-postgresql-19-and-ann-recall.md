# ADR 0022: PostgreSQL 19, the ANN backfill, the short-pool fallback and the ANN cut

**Status:** Accepted
**Date:** 2026-12-06
**Amends:** [ADR 0002](0002-knowledge-storage.md) (the PostgreSQL version), [ADR 0011](0011-production-embeddings-and-process-binding.md) (the CI image and when the ANN read answers) and [ADR 0018](0018-snapshot-reads-and-stored-match-vectors.md) (the text-search allowlist)

## Context

- PostgreSQL 19 was released on 19 November 2026. The factory database ran PostgreSQL 18 (`pgvector/pgvector:pg18`) and Temporal's Compose database ran PostgreSQL 16. PostgreSQL 19 has no built-in vector type, so pgvector stays the vector store. `pgvector/pgvector:pg19` ships pgvector 0.8.7.
- Migration 028 created `knowledge_ann_embeddings` empty. A 1536-dimension vector cached in `knowledge_embeddings` before 028 never reached it. "Pending" is decided by the `real[]` cache, so that vector was never embedded again either. An ANN read could not return its section, and the embedded count, taken from the `real[]` cache, did not report the gap.
- The ANN read fell back to the exact scan only when it found no visible section. Vectors are keyed by text digest and outlive releases. Many of the nearest stored vectors can belong to sections that are not served at the read's release, and HNSW is approximate: a graph with many identical vectors can return only some of a workspace's rows, or none. A read that found 5 visible sections where the exact scan would return 100 answered with 5 and no warning.
- PostgreSQL 19 installs three more text-search configurations: `esperanto`, `estonian` and `polish`.

## Decision

1. **PostgreSQL 19.** CI, the release gate and Compose use `pgvector/pgvector:pg19` for the factory database. Compose runs Temporal's own database on `postgres:19`. In CI Temporal already shares the factory service. Temporal 1.29.1 (`DB=postgres12`) sets up its schema and the default namespace on PostgreSQL 19 unchanged. The Compose Temporal database no longer sets `POSTGRES_DB`: auto-setup creates the `temporal` database only when its name differs from the user, and with `POSTGRES_DB=postgres` it failed on any PostgreSQL version.
2. **Migration 038** copies each 1536-dimension `real[]` row that is missing from the ANN table, with the same key, data policy and creation time. It is idempotent, does not overwrite a row already in the ANN table, and copies nothing for a migration role that is subject to row-level security. Decision 3 keeps those sections searchable.
3. **Short-pool fallback.** An ANN read stands in for the exact scan only when it returns at least `min(fetch, embedded)` visible sections, where fetch is the exact scan's `min(scan_cap, max(2*pool, pool+50))` and embedded is the visible embedded count. Otherwise the exact scan answers. Ranking, warnings and the visibility statement are unchanged. The exact scan was already the fallback.
4. **The ANN cut keeps the nearest.** The ANN read takes the nearest `scan_cap` digests and then reads their sections. One digest can be the text of several sections, so that read can hold more than `scan_cap` rows. It was cut in URI order and could drop the nearest section. It is now cut by exact cosine, then URI and ordinal.
5. **Text-search allowlist.** The allowlist is the set of `pg_catalog` configurations of PostgreSQL 19, and a test compares it with the server's. A configuration that an older server lacks is still refused by `set_config`.

## Consequences

- All tests pass on PostgreSQL 19.0 with pgvector 0.8.7, including the migrations from 001, the live Temporal tests and the showcase.
- Upgrading a database: install pgvector 0.8.7 or later in the new cluster before `pg_upgrade`, run `ALTER EXTENSION vector UPDATE` and `ANALYZE` after it, and give the HNSW rebuild enough `maintenance_work_mem`. Migration 038 runs at the next start of factoryd.
- PostgreSQL 19 compresses new TOAST data with LZ4 by default. This affects the `real[]` cache and `tsvector` columns. `vector` columns use external storage and are not compressed.
- Under forced row-level security the app role can use the HNSW index: the policy becomes a one-time filter and the distance is the index order, not a qual. The planner chooses it when the workspace holds most of the table and an exact scan for a small workspace. The full-text and trigram GIN indexes are still not used on the app role (ADR 0018).
- A read whose ANN pool is short now costs one more statement, the exact scan.
- HNSW recall depends on the graph. With the test double's sparse vectors, a cluster of near-identical rows of one workspace can form a component that an index scan cannot leave, so a scan of another workspace returns none of its rows at any `ef_search`. Before decision 3 the ANN tests passed only through the zero-hit fallback. They now check that the index is used under forced row-level security and that the answer is right whichever path answered. They do not claim HNSW recall. Real embeddings are dense, but the fallback is what keeps a short ANN pool from losing sections.
- The in-process Temporal test environments of `internal/demo` set an idle timeout of two minutes. Their activities use PostgreSQL, and the SDK default of three seconds failed `Test38GRerunIsDeterministic` under `-race` on a four-core machine without any defect.
- Not decided here: storing every dimension in one pgvector column with a per-dimension `halfvec` HNSW expression index, and partitioning the ANN table by workspace. On 20,000 vectors of dimension 1536 a `halfvec` HNSW index was 78 MB against 183 MB for `vector`. That change touches ranking and receipts and needs its own ADR and a benchmark.

## Update (2026-12)

The product had not been deployed, so migrations 001 to 038 were squashed into a baseline that creates the current schema on an empty database, now split by subsystem into `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`. Decision 2 (the ANN backfill, migration 038) and the "Upgrading a database" consequence no longer apply: a fresh database writes 1536-dimension vectors to `knowledge_ann_embeddings` from the start. Decisions 1, 3, 4 and 5 stand.
