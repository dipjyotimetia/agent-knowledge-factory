# migrations

SQL files embedded by `embed.go` and applied by
`internal/storage/postgres` `(*DB).Migrate` in name order, each in its own
transaction.

- `001_init.sql` is the whole schema, consolidated before the first
  deployment. It is organized in numbered sections; the table of contents is
  at the top of the file.
- Never edit a file that has been applied to a deployed database. Each applied
  file is checksummed, and a changed file fails startup with "changed after it
  was applied". Until the first deployment, schema changes may still be folded
  into `001_init.sql`; after it, add a new file instead.
- Add a new file with the next number (`002_<name>.sql` after `001_init.sql`).
  A name lower than the highest applied one fails as out of order.
- Tables with workspace data use row-level security. The app and operator
  roles are not superusers and do not bypass RLS. Add a new table to one of
  the lists in the row-level security section at the end of `001_init.sql`,
  or give it the same `ENABLE`, `FORCE` and policy statements in the new file.
- Role grants live in Go, in `GrantAppRole` (`internal/storage/postgres/db.go`),
  not in the SQL files. A new table needs a grant there, or the app role
  cannot use it.
- `audit_events` is append-only for the runtime role: `GrantAppRole` withholds
  UPDATE and DELETE, and the `audit_events_guard` trigger refuses UPDATE for
  every role and DELETE for all but a superuser. Do not add an update or
  delete path. Nothing in the service writes `audit_chain_genesis`.

Test: any package that calls `testutil.OpenMigrated` applies every migration,
for example `go test -count=1 ./internal/storage/postgres/` (needs PostgreSQL).
