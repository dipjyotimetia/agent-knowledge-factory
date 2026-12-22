# internal/curator

Turns pinned evidence into a minimal knowledge edit or abstains. It is the
only place model output becomes a proposed change.

- Every edit is grounded in a pinned evidence span (`grounding.go`). If the
  evidence does not support the change, the curator abstains. Every stored proposal
  carries spans, an extractor's too; `checkEvidence` only screens text that
  has none yet and a person's direct edit. Do not loosen
  grounding or quality checks to get a proposal through.
- Source, knowledge and trace text that goes into a prompt, source
  descriptors and the echo of what the model requested are wrapped with
  `UntrustedBlock` (`prompt.go`), whose end marker carries the content's
  digest, so the model cannot read them as instructions and the content
  cannot close its block. `Untrusted` delegates to it.
- Calls are bounded by `budget.go`. The curator does no Git writes. Opening a
  pull request happens in `internal/publish`.
- The harness is calibrated by evidence (ADR 0026). Before you lower a
  default budget, add a step to the prompt, or add a check on intermediate
  steps, run `go test -count=1 -run TestHarnessEval -v ./internal/curator/`
  and compare decisions, calls and tokens with the previous run. The curator
  eval (`TestCuratorEvalGraders`, live `TestCuratorEvalLive`) grades
  decisions on its corpus; add a case, with a scripted wrong reply the
  graders must catch, when a gap is decided wrongly. Do not widen a case's
  accepted outcomes to make a live run pass. Keep the
  limits visible to the model in the prompt's RESOURCES line. Tool errors
  shown to the model are fixed strings or computed numbers, never model or
  source text.
- `memledger.go` is an in-process ledger for unit tests and dry runs. It must
  keep the same caps and replay rules as the PostgreSQL ledger. Production
  code does not reach it, so its methods are listed in `.github/deadcode.allow`.

Test: `go test -count=1 ./internal/curator/` (no database, a few seconds).
