# Retention

Retention deletes operational rows past their window. It runs in the worker's
daily `retention` batch job (`kfactory jobs list`) and on demand with `kfactory retain`.
Every delete is batched (`AKF_RETENTION_BATCH`, default 1000) in its own
transaction, and the job renews its lease while it runs. Counts, never content, go to the audit
chain and to the `akf_retention_rows_deleted_total` counter.

Git is the source of truth for approved knowledge and is never touched.
`audit_events` is never deleted.

## Configuration

```yaml
workspace:
  retention_days: 30          # stored by `kfactory init` (a re-run applies a changed non-zero value); the fallback window
retention:
  classes:                    # days per class; missing or 0 uses the default below
    query_logs: 14
    traces: 7
    operations: 60
  keep_releases: 5            # installed releases kept as rollback targets
  release_pruning: true       # default true
  embedding_purge: true       # default true
```

Both `factory-worker` and `kfactory retain` read the block. An unknown class or a
value outside 0 to 3650 days fails config load.

| Class | Rows | Default window |
|---|---|---|
| `traces` | `trace_records` | insert-time expiry (`retention_days` at import) |
| `curator_payloads` | `curator_payloads` (replay payloads) | insert-time expiry |
| `query_logs` | `query_logs` | `retention_days` |
| `snapshots` | `source_snapshots`, their `evidence_links`; bodies still cited by an attempt are emptied instead | `retention_days` |
| `source_sync_runs` | `source_sync_runs` | `retention_days` |
| `source_changes` | `source_changes` | 4 x `retention_days` |
| `knowledge_claims` | claims not in the active release | `retention_days` |
| `experience` | `experience_events`, run summaries | insert-time expiry |
| `learning` | idle learning candidates with no gap link | `retention_days` |
| `feedback` | feedback text (insert-time expiry); then unlinked receipts | `retention_days` |
| `webhook_deliveries` | publication webhook deliveries with no operation | 30 |
| `webhook_receipts` | `source_webhook_receipts` (replay dedupe) | 30 |
| `sync_requests` | `source_sync_requests` in state `done` | `retention_days` |
| `operations` | finished (`rejected`, `promoted`, `superseded`, `held`) publication operations with no receipt and no candidate | 90 |

A class whose rows carry an insert-time expiry can only be shortened by an
override: the row goes at whichever comes first.

## What is kept, and why

- `audit_events`: the hash chain. Append-only for every runtime role.
- `publication_receipts`, `knowledge_releases`, `publication_control_events`,
  `release_quarantines`, `revocation_events`, `knowledge_withdrawals`: the record
  of what was gated, served, rolled back, revoked and withdrawn. Rollback and the
  release gate read them.
- Publication operations that a receipt or candidate references: the receipt is
  the gate's evidence and names the operation.
- `gap_reports`, `gap_events`, `proposals`, `investigation_attempts`,
  `curator_actions`, `curator_decisions`, `operation_ledger`,
  `evaluation_runs`: the provenance chain from a gap to a pull request. Gap proof,
  `gap_release_effects`, review summaries and the learning metrics read them, and
  the operation ledger is the idempotency record that stops a duplicate pull
  request. Their text columns are bounded and sanitized. Use [erasure](erasure.md)
  for a specific subject.
- `execution_*` replay tables: append-only receipts a promotion verifies.
- Content-free receipts (`ingestion_receipts`, feedback receipts) outlive their
  content by design and then expire on their own window.

## Release pruning

Each promotion stages a full copy of the index under the new commit and marks
the previous release's rows superseded. Without pruning, storage grows with
releases x corpus. Retention deletes the `knowledge_items` rows (with their
search rows and sections, by cascade) and the `knowledge_source_links` of a
release outside the kept set, then sets `knowledge_releases.pruned_at`. The kept
set is:

- the active release and the last safe release;
- the newest `keep_releases` installed releases;
- a release named by an open quarantine;
- the base release of an investigation attempt still queued, running, in review
  or parked;
- the baseline of an execution comparison from the last seven days;
- any release that shares a commit with one of the above.

Nothing is pruned while the workspace has a publication hold or a legal hold.
Each batch takes the workspace row lock that promotion and rollback take, so a
release that a concurrent switch is making active is never pruned underneath it.
The release row, its receipt and control history stay.

A pruned release is refused as a rollback target (`rollback target refused
(pruned)`) and as a replay target. See [rollback](rollback.md).

Set `release_pruning: false` to keep the index rows of every
superseded release.

## Embedding purge

The embedding cache (`knowledge_embeddings` and `knowledge_ann_embeddings`) is
keyed by section digest. Retention deletes a row when:

- no section in the database has its digest any more (the text left every
  retained release and every live candidate); rows younger than an hour are
  left alone so a vector being stored for a just-staged section is not lost; or
- its digest belongs only to withdrawn items or items whose source link is
  revoked or no longer shareable, and to no served item of the active release.
  The re-embed workflow embeds served sections only, so it does not recompute
  them.

Set `embedding_purge: false` to keep the cache.

## Legal hold

A legal hold suspends every retention delete, including expiry-based ones,
release pruning and the embedding purge, and refuses erasure.

```bash
kfactory legal-hold set    --config <config> --workspace <id> --reason litigation
kfactory legal-hold status --config <config> --workspace <id>
kfactory legal-hold clear  --config <config> --workspace <id> --reason litigation-ended
```

The commands need `operator.actor_id` and `AKF_OPERATOR_DATABASE_URL` (the
`akf_operator` role), like publication control. A database trigger rejects a
change from any other role. Setting and clearing are audited
(`legal-hold-set`, `legal-hold-cleared`) with the reason code and actor.
`kfactory retain` prints `retention suspended` while a hold is set. Rows whose
insert-time expiry passed during the hold are removed on the first pass after it
is cleared.
