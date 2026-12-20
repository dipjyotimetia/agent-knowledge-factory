# migrations

SQL files embedded by `embed.go` and applied by
`internal/storage/postgres` `(*DB).Migrate` in name order, each in its own
transaction.

- `001_foundation.sql` to `008_row_level_security.sql` are the whole schema of
  a fresh install, one file per subsystem: foundation (extensions, roles,
  workspaces, audit and read logs, erasure ledger), sources, knowledge index,
  agents and feedback, publication, curation and learning, lifecycle and
  replay, then row-level security. Each file depends only on earlier files.
- The baseline is frozen at the first tagged release, `v0.1.0`. Until that
  tag exists, 001 to 008 may be edited in place, and a table belongs in the
  file of its subsystem; anyone running from `main` must recreate their
  database after such an edit. From `v0.1.0` on, never edit a file that is in
  a tagged release: each applied file is checksummed, and a changed file
  fails startup with "changed after it was applied".
- A schema change is a new file with the next number (`009_held_pointer_guard.sql`
  set the precedent before `v0.1.0`; `011` was retired with the contradiction probe, `013_model_turns.sql` widened the reservation bound, so the next file is `014_<name>.sql`). A name lower than the
  highest applied one fails as out of order. The pre-upgrade job applies it
  while the previous release still serves, so it must be additive (expand,
  then contract in a later release). See `docs/runbooks/upgrade.md`.
- Tables with workspace data use row-level security, ENABLEd and FORCEd. The
  app and operator roles are not superusers and do not bypass RLS.
  `008_row_level_security.sql` lists every tenant table of the baseline; before
  `v0.1.0` add a new one there with its policy, afterwards in the new file
  that creates it.
- Role grants live in Go, in `GrantAppRole` (`internal/storage/postgres/db.go`),
  not in the SQL files. A new table needs a grant there, or the app role
  cannot use it.
- `audit_events` is append-only for the runtime role: `GrantAppRole` withholds
  UPDATE and DELETE, and the `audit_events_guard` trigger refuses UPDATE for
  every role and DELETE for all but a superuser. Do not add an update or
  delete path. Every row is hash version 2 (`audit_events_hash_version_check`);
  there is no legacy or unhashed row.
- `query_logs` (read attribution) is append-only too: `GrantAppRole` withholds
  UPDATE and the `query_logs_guard` trigger refuses it for every role.
  Retention and erasure delete whole rows.

Test: any package that calls `testutil.OpenMigrated` applies every migration,
for example `go test -count=1 ./internal/storage/postgres/` (needs PostgreSQL).
