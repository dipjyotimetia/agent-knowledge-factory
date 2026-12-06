# migrations

SQL files embedded by `embed.go` and applied by
`internal/storage/postgres` `(*DB).Migrate` in name order, each in its own
transaction.

- Never edit a file that has been merged. Each applied file is checksummed,
  and a changed file fails startup with "changed after it was applied".
- Add a new file with the next number (`031_<name>.sql` after `030_...`). A
  name lower than the highest applied one fails as out of order.
- Tables with workspace data use row-level security. The app and operator
  roles are not superusers and do not bypass RLS.
- Role grants live in Go, in `GrantAppRole` (`internal/storage/postgres/db.go`),
  not in the SQL files. A new table needs a grant there, or the app role
  cannot use it.
- `audit_events` is append-only for the runtime role: `GrantAppRole` withholds
  UPDATE and DELETE, and the trigger (`030_audit_immutable.sql`, tightened in
  `031_audit_integrity.sql`) refuses UPDATE for every role and DELETE for all
  but a superuser. Do not add an update or delete path. `audit_chain_genesis`
  is written only by migration 031.

Test: any package that calls `testutil.OpenMigrated` applies every migration,
for example `go test -count=1 ./internal/storage/postgres/` (needs PostgreSQL).
