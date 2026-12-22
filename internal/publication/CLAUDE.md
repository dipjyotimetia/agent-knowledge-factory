# internal/publication

Validates a merged Git tree, runs the release gate and moves the published
pointer. Also holds operator publication control: hold, resume, rollback,
quarantine and clearing (`control*.go`, `quarantine.go`).

- Control needs the `akf_operator` database role (`ErrOperatorRole`) and is
  reachable only from `cmd/kfactory`. Do not call it from `internal/api`,
  `internal/mcpserver`, `internal/workflows` or the worker.
- Every path that moves the published pointer reads the persisted hold and
  checks the expected generation (`ErrGeneration`). Do not add one that skips
  either.
- A rollback target must be an ancestor of the current head (`IsAncestor` in
  `control_ops.go`). Do not relax the checks behind `ErrRollbackTarget`.
- Retention prunes old releases' index rows and sets `pruned_at` (`prune.go`,
  `internal/storage/postgres/retain_releases.go`). A pruned release is refused as
  a rollback (`pruned`) or replay target; do not serve or switch to one.
- An open pull request is never published knowledge. Publication starts from
  the default-branch head.
- Evidence comes from stored source versions (`Service.Sources`); nothing here
  contacts a provider. A merged file without valid evidence is withheld
  (`withhold.go`, ADR 0030): what is served instead must be the text of a Git
  commit, and the quarantine gate reads both the raw Git tree and the served tree. Do not extend
  withholding to another gate, and do not serve a withheld file.
- Control actions are written to the append-only audit log (`internal/audit`).

Test: `go test -count=1 ./internal/publication/` (needs PostgreSQL with the
`akf_app` and `akf_operator` roles; `make db-init`). See
`docs/runbooks/publication.md` and `docs/runbooks/rollback.md`.
