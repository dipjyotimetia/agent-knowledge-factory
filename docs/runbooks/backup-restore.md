# Backup and restore

Git is the source of truth for approved knowledge. PostgreSQL is operational state plus a rebuildable index. Back up the database; do not rely on Git to recover it.

## Recovery objectives

Proposed targets per workspace. Agree them with the service owner and prove them with the quarterly drill below.

| Store | What is lost beyond the RPO | RPO | RTO |
|---|---|---|---|
| PostgreSQL (operational state, audit chain, feedback, receipts) | History no other system holds | 5 minutes with WAL archiving and PITR; 24 hours with nightly `pg_dump` only | 1 hour (restore, `kfactory init`, start, verify) |
| Git knowledge repository (GitHub) | Nothing the factory can rebuild; GitHub is the record | GitHub's own durability; keep a mirror for repository deletion | 15 minutes to repoint `workspace.knowledge_repo` at a mirror |
| Temporal | In-flight workflows and schedules | Not backed up by default: in-flight attempts restart from Postgres | 30 minutes; schedules are recreated by the worker at start |
| Secrets (GitHub App key, tokens, embedding key) | Access | Your secret manager's | Restore time of the secret manager |

Search availability during a database restore is zero: factoryd's `/readyz` fails while Postgres is down. Plan the RTO around that.

## What can be rebuilt from Git

- The published knowledge index: `knowledge_items`, `knowledge_search_index`, sections and the release pointer's served tree. `kfactory index --bootstrap` queues validation of the default-branch tree, and publication promotes it only after the evaluation gate passes.
- The embedding caches (`knowledge_embeddings`, `knowledge_ann_embeddings`). The re-embed workflow refills them when an embeddings provider is configured.

A rebuild is a new release, not the old one. Receipts, generations and holds are not recreated, and an open pull request is not published knowledge.

## What cannot be rebuilt

These exist only in PostgreSQL. Losing them loses history that no other system holds:

- The audit chain (`audit_events`), including its hash links.
- Feedback and its classifications, experience events and run summaries.
- Gaps, gap events, proposals, validation and evaluation runs, and publication receipts, releases, holds and quarantines.
- Ledgers and budgets: `operation_ledger`, `curator_actions`, `curator_decisions`, `curator_budgets`.
- Learning candidates and gap history.
- Source snapshots (they expire under retention).

## Backups

- Take a logical dump of the factory database with the installer role: `pg_dump --format=custom --file akf.dump "$AKF_INSTALLER_DATABASE_URL"`. Keep it encrypted and apart from the operator DSN.
- For a short recovery point objective, enable continuous WAL archiving and point-in-time recovery on the Postgres service (managed services offer this). Run `pg_dump` as well, so a restore does not depend on one mechanism.
- Copy backups to a second region (object storage replication or the managed service's cross-region backup). A backup in the failed region does not help a regional failover.
- Back up before deploying a release that adds a migration. There is no in-place downgrade; rollback is a restore plus the older binary.
- Temporal keeps its own database. Losing it drops in-flight workflows. The next scheduled drain and the publication loops re-create work from Postgres, but back it up if you need running attempts to survive.
- Secrets (GitHub App key, tokens, the embedding key) are not in the dump. Restore them from your secret manager.
- Keep a log of privacy actions taken after each backup (the `kfactory erasure export` ledger, source revocations, knowledge withdrawals, quarantines) outside the database, for example in the ticket system. A restore needs it; see step 6 below.

## Consistency across Git, PostgreSQL and Temporal

The three stores are not backed up atomically. The factory is built so that the order below gives a consistent state:

- **Git is ahead of Postgres after a restore.** Commits merged after the backup exist in Git but have no release, receipt or operation in Postgres. That is safe: an unpublished commit is not served. The worker's reconcile loop (every minute) enqueues the default-branch head, and publication validates and gates it like any new merge. Never copy a newer `published_sha` or pointer column into the restored database by hand.
- **Postgres may name a commit Git no longer has** (force-push or a restored mirror that is behind). Publication refuses a pointer move to a commit that is not an ancestor of the head; use `kfactory publication status` and, if needed, the operator `rollback` or `quarantine` commands. Do not edit pointer columns.
- **Temporal may be ahead of or behind Postgres.** A workflow that refers to an attempt the restored database does not have fails its activity and ends; one the database expects but Temporal lacks is dispatched again, because dispatch is keyed on the attempt id. Restoring Postgres without Temporal is supported. Restoring Temporal to a point newer than Postgres is not useful; prefer an empty Temporal namespace over a mismatched one.

Restore order: **secrets, then PostgreSQL, then Temporal (or a fresh namespace), then factoryd, then the worker.** Start the worker last and with `AKF_PAUSE_INTAKE=1` so no new investigation starts until the checks in the procedure pass.

## Restore procedure (also the quarterly drill)

Run this against a scratch database at least once per quarter, and time it against the RTO.

1. Create an empty database with pgvector available, then restore: `pg_restore --no-owner --dbname "$SCRATCH_URL" akf.dump`. For PITR, restore the base backup and replay WAL to the chosen time. Record the restore point; it decides which actions step 6 must re-apply.
2. Create the `akf_app` role as in the [operations guide](../operations-guide.md#5-postgres) and run `kfactory init --workspace <id>` with `AKF_INSTALLER_DATABASE_URL` set to the scratch database. It applies any missing migrations and re-grants the runtime role.
3. Start `factoryd` against the scratch database with `AKF_MIGRATE_ON_START=0` and check `/readyz`.
4. Verify the audit chain: `kfactory audit verify --workspace <id>`. It must print `audit chain ok`. A failure means rows were lost or altered; stop and restore an earlier backup.
5. Compare the published release with Git: check `kfactory publication status` reports the expected head, or run `kfactory index --bootstrap` and confirm the operation reaches a held receipt, then resume it as the operator.
6. **Re-apply privacy and safety actions taken after the restore point.** A restore brings back rows that were erased, revoked or withdrawn after the backup was taken. Before serving traffic, replay every such action from the log kept outside the database, oldest first:
   - Erasure requests: `kfactory erasure apply --file <latest erasure-ledger.jsonl> --yes`. Export the ledger with `kfactory erasure export` after every erasure and store it with the backups; see [erasure](erasure.md). Re-run each erasure recorded since the restore point, even if you believe it was already applied, so the restored database matches the request. It is designed to be repeatable.
   - Source revocations: `kfactory sources revoke --source <id> [--location <loc>] --reason <code> --yes`. Sources removed from the configuration are revoked again by the worker's registry reconciliation at start; operator revocations are not and must be replayed.
   - Knowledge withdrawals: `kfactory knowledge withdraw --uri <kb://...> --reason <code> --yes`.
   - Publication quarantines and holds: `kfactory publication quarantine` / `hold` with the current `--expected-generation`.
   - Then let retention run (it runs daily; or wait for the next pass) so rows past their expiry at the restore point are deleted.
   Record each replayed action in the restore record. Do not serve the restored workspace before this step is complete.
7. Start the worker with `AKF_PAUSE_INTAKE=1`. Check its `/readyz` turns 200 (it retries Postgres, GitHub and Temporal at start), `akf_publication_queue_oldest_seconds` drops back to 0 after reconciliation, and `kfactory publication status` shows the expected head. Then clear `AKF_PAUSE_INTAKE`.
8. Record the date, the backup used, the restore point, the actions replayed in step 6, the measured RTO and the result.

Publication control (hold, rollback, resume, quarantine) stays an operator-only CLI capability after a restore. Read the persisted hold and generation before moving the pointer; do not edit pointer columns by hand.

## Disaster recovery: region loss

The factory holds no state outside Postgres, Git, Temporal and the secret manager, so a region failover is a restore into the standby region.

Prepare in advance:

- A standby Postgres in the second region: a managed cross-region read replica (lowest RPO), or cross-region copies of the WAL archive and dumps.
- Temporal reachable from the standby region (Temporal Cloud with a multi-region namespace, or a namespace you can create there; an empty namespace is acceptable, see consistency above).
- The secrets replicated to the standby region's secret manager.
- The Helm release values for the standby cluster, with `worker.replicaCount: 0` until failover.
- GitHub is regional only to GitHub; nothing to fail over. The webhook URL must point at a DNS name you can move.

Failover:

1. Declare the primary lost. Make sure the primary factoryd and worker are stopped or cannot reach the database, so two regions never publish at once. Publication is fenced by lease tokens and generations within one database, not across two.
2. Promote the replica, or restore the latest backup in the standby region (procedure steps 1 to 4).
3. Do step 6 for actions after the replica's last replayed transaction or the backup's restore point.
4. Deploy factoryd, then the worker with `AKF_PAUSE_INTAKE=1` (step 7). Move the DNS name for the API and the GitHub webhook. Missed webhooks are covered by the reconcile loop.
5. Clear `AKF_PAUSE_INTAKE` once publication status matches Git.

Failback is the same procedure in the other direction, from a fresh backup of the now-primary standby.
