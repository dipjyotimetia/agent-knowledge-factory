# internal/curator

Turns pinned evidence into a minimal knowledge edit or abstains. It is the
only place model output becomes a proposed change.

- Every edit is grounded in a pinned evidence span (`grounding.go`). If the
  evidence does not support the change, the curator abstains. Do not loosen
  grounding or quality checks to get a proposal through.
- Source, knowledge and trace text that goes into a prompt is wrapped with
  `Untrusted` so the model cannot read it as instructions.
- Calls are bounded by `budget.go`. The curator does no Git writes. Opening a
  pull request happens in `internal/publish`.
- `memledger.go` is an in-process ledger for unit tests and dry runs. It must
  keep the same caps and replay rules as the PostgreSQL ledger. Production
  code does not reach it, so its methods are listed in `.github/deadcode.allow`.

Test: `go test -count=1 ./internal/curator/` (no database, a few seconds).
