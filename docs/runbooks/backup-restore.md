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

Restore order: **secrets, PostgreSQL, operator verification, private API and worker, then ingress**. Temporal can use a fresh namespace; do not attach a restored workspace to a live primary's namespace and task queue.

## Restore procedure (also the quarterly drill)

Use a scratch database and synthetic data for the first drill. Keep the restore DB on private networking. Keep old and restored API ingress closed to workspace traffic and the restored worker scaled to zero. Set `AKF_RESTORE_MODE=1` on the restored API and worker deployments as a startup interlock; it blocks both binaries (including stdio), not the operator CLI. Changing an environment variable does not stop an already-running instance. Neither `AKF_PAUSE_INTAKE` nor a publication hold hides existing knowledge from readers.

1. Restore into the isolated database (`pg_restore --no-owner --dbname "$SCRATCH_URL" akf.dump`, or PITR). Record the restore point. Fence the old writer if this is a failover, including already-running processes and access to the primary.
2. Provision the roles and extensions, then run `kfactory init --workspace <id>` with the scratch installer DSN. Run `kfactory preflight` with the installer and runtime DSNs. Keep the serving credentials out of the installer job.
3. Run `kfactory audit verify --workspace <id>` and inspect `kfactory publication status` using the operator DSN. Verify the expected release and apply a publication hold with the currently observed generation if not already held. An audit error or an unexplained release stops the restore.
4. **Replay every post-restore-point safety action before starting either serving process.** Use the ledger kept outside the database. Re-apply erasures with `kfactory erasure apply --file <latest erasure-ledger.jsonl> --yes`, source revocations with `kfactory sources revoke`, knowledge withdrawals with `kfactory knowledge withdraw`, and missing quarantine/hold actions with `kfactory publication`. Read the new generation after each control action. Record each replay and verify the audit chain again. If the external log is missing or incomplete, keep the workspace isolated.
5. With ingress still private, remove `AKF_RESTORE_MODE` from the API only. Verify health and run authenticated search, context and direct-get checks using the same role and scopes that could previously read the withdrawn, erased or revoked items. The old results must be gone and a known-good control item must still be visible. A staging ingress must not share a CDN cache or route with production. Recheck any applicable retention deadlines before exposing restored data.
6. Attach the replacement worker to its verified Temporal namespace. Remove its interlock and keep `AKF_PAUSE_INTAKE=1`. Publication remains held until the operator verifies reconciliation and explicitly resumes with the current generation. If a replayed incident hold should remain in force, do not resume it. Observe publication queue age and both worker readiness probes. Only then switch ingress/webhooks over and, if appropriate, clear the curation pause.
7. Record the restore point, replayed actions, RPO, RTO, and the positive and negative read checks. In a drill, never switch public DNS or use production credentials.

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
2. Apply the isolated restore procedure above, replaying actions after the replica's last replayed transaction or the selected restore point.
3. Move the API and GitHub webhook DNS only after the private verification gates pass. Missed merge events are covered by reconciliation.

Failback is the same procedure in the other direction, from a fresh backup of the now-primary standby.
