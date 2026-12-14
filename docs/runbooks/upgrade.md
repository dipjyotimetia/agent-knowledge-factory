# Upgrade

This runbook moves an installation from one release to the next. A first install is in [install on Kubernetes](install-kubernetes.md).

## Versions and compatibility

- Releases are Git tags `vMAJOR.MINOR.PATCH`. The tag is the image tag and the chart `appVersion`; the chart version is the tag without the `v`.
- Read the [changelog](../../CHANGELOG.md) entry of every release you cross. It names configuration, chart value and schema changes.
- Upgrade one release at a time when a release says so in the changelog. Otherwise a direct upgrade to a later release is expected to work, because migrations apply in order.
- The schema only moves forward. There are no down migrations. Each applied migration file is checksummed, and an applied file must never change.
- The migration baseline (`migrations/001_foundation.sql` to `008_row_level_security.sql`) is frozen from the first tagged release, `v0.1.0`. A database created from `main` before that tag may need to be recreated after a baseline change; see [the migration rules](../../migrations/CLAUDE.md).

## How a Helm upgrade migrates

`helm upgrade` runs the pre-upgrade hook first: a hook copy of the new config and a Job that runs the new image's `kfactory init` with the installer role. The Job applies new migration files and the grants. While it runs, the previous release's pods keep serving on their own ConfigMap. Only after the Job succeeds does Helm update the ConfigMap and roll the Deployments.

So for a while the previous binary runs against the new schema. Every migration must keep the previous release working:

- Additive changes only in one release: new tables, new nullable columns or columns with a default, new indexes. Each file runs in one transaction, so `CREATE INDEX CONCURRENTLY` is not available, and an index on a large table blocks writes to it while it builds.
- Expand, then contract. To rename or drop, release N adds the new shape and writes both; release N+1 reads the new shape; a later release drops the old one.
- A new table needs its grant in `GrantAppRole` and, if it holds workspace data, row-level security in the same file.

## Steps

1. Read the changelog and the new chart's `values.yaml`. Render the new chart with your values and compare: `helm diff upgrade` if you use the plugin, or `helm template` of both versions.
2. Back up the database as in [backup and restore](backup-restore.md). Record the backup's name; it is the rollback path if a migration is not additive.
3. Check the current state:

   ```bash
   kubectl -n akf exec deploy/akf-worker -- /kfactory version
   kubectl -n akf exec deploy/akf-worker -- /kfactory publication status
   ```

   An upgrade does not need a publication hold. Hold first (`kfactory publication hold`, operator workstation) only if the changelog asks for it or you want no promotion during the rollout.
4. Upgrade:

   ```bash
   helm upgrade akf oci://ghcr.io/dipjyotimetia/charts/akf --version <new-chart-version> \
     --namespace akf -f values.yaml
   ```

   A failed Job stops the upgrade before any pod changes. Read it with `kubectl -n akf logs job/akf-migrate`.
5. Verify:
   - `kubectl -n akf rollout status deploy/akf-factoryd` and `deploy/akf-worker`.
   - `/readyz` answers 200 on factoryd (`kubectl -n akf port-forward svc/akf-factoryd 8080:8080`, then `curl --fail http://127.0.0.1:8080/readyz`).
   - `kfactory version` in a new pod prints the new tag. `kfactory publication status` shows the same active release as before.
   - On an operator workstation, `kfactory audit verify` succeeds.
   - A search with an agent token returns results.

## Rolling back

- **Binary rollback.** `helm rollback akf <revision>` restores the previous Deployments and ConfigMap. The previous binary works only if the release's migrations were additive, which is the rule above. The rollback does not run the migration Job and does not undo migrations. The schema stays at the newer version, and the previous binary keeps running on it.
- **Schema rollback.** There is none in place. If a migration was not additive and the previous binary fails on the new schema, restore the backup from step 2 as in [backup and restore](backup-restore.md), then roll back the release. Data written after the backup is lost unless you have point-in-time recovery.
- **Knowledge rollback** is a different operation: an operator rolls back the published release with `kfactory publication rollback` ([rollback and recovery](rollback.md)). It does not touch the schema or the binaries.

## Migration errors

These errors stop `kfactory init`, the migration Job and factoryd when it migrates on start. Nothing is applied.

- `migration <file> changed after it was applied`: the file in the new image differs from the one recorded in `schema_migrations`. An applied file was edited, which the migration rules forbid. Do not edit `schema_migrations` to get past it. Deploy a release whose file matches the applied one, and ship the change as a new file. On a database created from `main` before `v0.1.0`, where the baseline was edited, recreate the database.
- `out-of-order migration <file>`: a file was added with a name lower than the highest applied file. Usually a branch added `009_x.sql` after `010_y.sql` was deployed. Rename the new file to the next number above the highest applied one and release again.
- `workspace <id> already exists with knowledge repository "<owner/repo>" and root "<root>"; the configuration names ...`: only `kfactory init` (the upgrade Job) reports this, after the migrations and grants have run. `init` is idempotent: it creates the workspace row once and afterwards checks that `workspace.knowledge_owner`/`knowledge_repo` and `workspace.knowledge_root` in the config still match the stored row. They differ, so the config points this workspace at another knowledge repository or root. That is refused on purpose: published releases, pointers and receipts of the workspace belong to the stored repository. If the config change was a mistake, put the values back and upgrade again. If you really are moving to a different repository, treat it as a new workspace (a new `workspace_id`, a new deployment and a bootstrap from that repository) rather than editing the row.

On an existing workspace `init` applies a changed `workspace.display_name`, and a changed `workspace.retention_days` when the config sets a non-zero value, and prints what it changed (for example `workspace <id> already initialized; updated retention_days 30 -> 90`). It never changes the knowledge repository, the root, the published pointer or the hold. A config without `display_name` resets the stored name to the workspace id.


## Worker rollout with waiting reviews

The Helm worker Deployment defaults to `Recreate`. The HTTP/MCP deployment
still rolls normally. This avoids new/old pollers and background loops
overlapping on a planned upgrade, at the cost of a short processing pause.
Work remains in PostgreSQL and Temporal. It does **not** make incompatible
Temporal workflow changes safe: replay histories from waiting and in-flight
reviews on the next build first, and retain the old build for rollback.

Before opting into `worker.allowRollingUpgrade=true`, qualify the exact old
and new image/config pair on the same primary and workspace. With a review in
flight, overlap both builds, redeliver a synthetic merge, and verify one
publication receipt, no duplicate PR and continued hold/rollback/withdrawal
enforcement. Re-run after any change to workflow commands or workspace
policy. Otherwise keep the default; for non-Helm fleets, drain and confirm the
old worker exited before starting its replacement.
