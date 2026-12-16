# internal/workflows

The Temporal workflow (`InvestigateGapWorkflow`) and its activity structs.
Workers register them in `cmd/factory-worker/main.go`. A new workflow or
activity is not live until it is registered there.

- Periodic batch work is not a workflow. It is a job in `internal/jobs`, run
  by the worker from the lease-fenced `scheduled_jobs` table (ADR 0027). Add a
  Temporal workflow only for work that must wait durably, such as a review.

- Workflow functions (`func XWorkflow(ctx workflow.Context, ...)`) must be
  deterministic. Do not use `time.Now`, `rand`, goroutines, maps iterated for
  order, model calls, HTTP or SQL in them. Use `workflow.Now`,
  `workflow.Go` and `workflow.Sleep`, and put every side effect in an activity.
- Changing the steps of a workflow that may have running executions breaks
  replay. From the first production deploy on, guard any step change with
  `workflow.GetVersion` and mock it in tests with `env.OnGetVersion`.
  `TestReplayRecordedHistories` replays the histories in
  `testdata/histories` and fails on such a change; record new histories
  beside the old ones as that directory's `README.md` describes.
- Activities that act on a workspace check `BoundWorkspace`. Keep that check.
- Workflows never merge. Auto-merge of non-skill knowledge is opt-in and off
  by default (ADR 0009). Skills are never auto-merged.

Test: `go test -count=1 ./internal/workflows/` (needs PostgreSQL; uses the
Temporal test environment, no server). The replay test alone needs neither:
`go test -count=1 -run TestReplayRecordedHistories ./internal/workflows/`.
