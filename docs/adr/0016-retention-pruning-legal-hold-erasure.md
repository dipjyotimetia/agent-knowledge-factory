# ADR 0016: Release pruning, per-class retention, legal hold and erasure

**Status:** Accepted
**Date:** 2026-12-06

## Context

Every promotion staged a full copy of the index under the new commit and kept the
previous release's rows, marked superseded, forever. The embedding cache was only
ever inserted into. Retention used one `workspaces.retention_days` for every data
class, had no way to stop for litigation, and left several operational queues
(finished publication operations, done sync requests, webhook receipts) growing
without bound. There was no way to honour a data-subject or takedown request, and
a backup restore brought erased data back.

Rollback already rebuilds a target's index from the exact Git SHA and revalidates
it, so the superseded rows were never needed to roll back.

## Decision

1. **Release pruning.** Retention deletes the staged index rows and source links
   of a superseded release outside a kept set: active, last safe, the newest
   `retention.keep_releases` (default 5), releases named by an open quarantine,
   the base of an in-flight attempt, recent replay baselines, and any release
   sharing a commit with those. `knowledge_releases.pruned_at` records it. The
   release row, receipt and control history are never deleted. A pruned release
   is refused as a rollback target (`TargetError` code `pruned`) and as a replay
   target. Nothing is pruned while the workspace is held. Each batch takes the
   workspace row lock that promotion and rollback take. On by default;
   `retention.release_pruning: false` restores the old behaviour.
2. **Embedding purge.** Cache rows whose digest no stored section references, or
   that belong only to withdrawn or source-revoked content, are deleted. On by
   default; `retention.embedding_purge: false` keeps them.
3. **Per-class retention.** `retention.classes` overrides the window per class
   and falls back to `retention_days`. Classes with an insert-time expiry can only
   be shortened. New classes cover finished publication operations without a
   receipt (default 90 days), done source sync requests and source webhook
   receipts. Audit events, receipts, release and control records, and the
   gap-to-pull-request provenance chain are not retention classes.
4. **Legal hold.** Migration 033 adds a workspace legal hold. While set,
   retention deletes nothing and erasure is refused. Only the operator role sets
   or clears it (`kfactory legal-hold`); a trigger enforces it in the database
   and every change is audited.
5. **Erasure.** `kfactory erasure erase` (operator role only) erases a source
   object or a term from snapshot bodies, embeddings, query logs, traces,
   feedback text and curator payloads, revoking a source object through the
   source revocation path. It writes an immutable `erasure_requests` row with a
   salted digest of the target and the row keys it touched, never the value, and
   reports the knowledge items in Git that still quote the target. Git history
   rewrite stays a manual procedure. `kfactory erasure export|apply` re-applies
   the ledger after a backup restore.

## Consequences

- A rollback further back than the kept set needs a revert commit through the
  release gate. Operators who need deeper rollback raise `keep_releases`.
- A legal hold can keep expired personal data past its window. That is its
  purpose; the hold is audited.
- The erasure digest confirms a known value; it does not hide a guessable one.
  The ledger is treated as confidential and readable only to the operator export.
- Erasure cannot reach Git, workflow histories in Temporal, logs or external
  backups. The runbook names each.

## Update (2026-12)

The product had not been deployed, so migrations 001 to 038 were squashed into a baseline that creates the current schema on an empty database, now split by subsystem into `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`. The legal hold of decision 4 is part of that baseline.
