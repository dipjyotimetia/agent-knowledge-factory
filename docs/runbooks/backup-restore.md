# Backup and restore

Git is the source of truth for approved knowledge. PostgreSQL is operational state plus a rebuildable index. Back up the database; do not rely on Git to recover it.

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
- Back up before every upgrade that adds a migration. There is no in-place downgrade; rollback is a restore plus the older binary.
- Temporal keeps its own database. Losing it drops in-flight workflows. The next scheduled drain and the publication loops re-create work from Postgres, but back it up if you need running attempts to survive.
- Secrets (GitHub App key, tokens, the embedding key) are not in the dump. Restore them from your secret manager.

## Restore drill

Run this against a scratch database at least once per quarter.

1. Create an empty database with pgvector available, then restore: `pg_restore --no-owner --dbname "$SCRATCH_URL" akf.dump`. For PITR, restore the base backup and replay WAL to the chosen time.
2. Create the `akf_app` role as in the [operations guide](../operations-guide.md#5-postgres) and run `kfactory init --workspace <id>` with `AKF_INSTALLER_DATABASE_URL` set to the scratch database. It applies any missing migrations and re-grants the runtime role.
3. Start `factoryd` against the scratch database with `AKF_MIGRATE_ON_START=0` and check `/readyz`.
4. Verify the audit chain: `kfactory audit verify --workspace <id>`. It must print `audit chain ok`. A failure means rows were lost or altered; stop and restore an earlier backup.
5. Compare the published release with Git: check `kfactory publication status` reports the expected head, or run `kfactory index --bootstrap` and confirm the operation reaches a held receipt, then resume it as the operator.
6. Record the date, the backup used and the result.

Publication control (hold, rollback, resume, quarantine) stays an operator-only CLI capability after a restore. Read the persisted hold and generation before moving the pointer; do not edit pointer columns by hand.
