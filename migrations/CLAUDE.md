# migrations

SQL files embedded by `embed.go` and applied by
`internal/storage/postgres` `(*DB).Migrate` in name order, each in its own
transaction.

- `001_baseline.sql` is the whole schema of a fresh install, grouped by
  subsystem. Until the first deployment it may be edited in place. From the
  first deployment on, never edit a file that has been merged: each applied
  file is checksummed, and a changed file fails startup with "changed after it
  was applied".
- A schema change after the baseline is a new file with the next number
  (`002_<name>.sql` after `001_baseline.sql`). A name lower than the highest
  applied one fails as out of order.
- Tables with workspace data use row-level security, ENABLEd and FORCEd. The
  app and operator roles are not superusers and do not bypass RLS. The
  baseline lists every tenant table in its last section; add a new one there
  (or in the new file) with its policy.
- Role grants live in Go, in `GrantAppRole` (`internal/storage/postgres/db.go`),
  not in the SQL files. A new table needs a grant there, or the app role
  cannot use it.
- `audit_events` is append-only for the runtime role: `GrantAppRole` withholds
  UPDATE and DELETE, and the `audit_events_guard` trigger refuses UPDATE for
  every role and DELETE for all but a superuser. Do not add an update or
  delete path. Every row is hash version 2 (`audit_events_hash_version_check`);
  there is no legacy or unhashed row.

Test: any package that calls `testutil.OpenMigrated` applies every migration,
for example `go test -count=1 ./internal/storage/postgres/` (needs PostgreSQL).
