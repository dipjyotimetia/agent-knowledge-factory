# internal/workflows

Temporal workflows and their activity structs. Workers register them in
`cmd/factory-worker/main.go`. A new workflow or activity is not live until it
is registered there.

- Workflow functions (`func XWorkflow(ctx workflow.Context, ...)`) must be
  deterministic. Do not use `time.Now`, `rand`, goroutines, maps iterated for
  order, model calls, HTTP or SQL in them. Use `workflow.Now`,
  `workflow.Go` and `workflow.Sleep`, and put every side effect in an activity.
- Changing the steps of a workflow that may have running executions breaks
  replay. From the first production deploy on, guard any step change with
  `workflow.GetVersion` and mock it in tests with `env.OnGetVersion`.
- Activities that act on a workspace check `BoundWorkspace`. Keep that check.
- Workflows never merge. Auto-merge of non-skill knowledge is opt-in and off
  by default (ADR 0009). Skills are never auto-merged.

Test: `go test -count=1 ./internal/workflows/` (needs PostgreSQL; uses the
Temporal test environment, no server).
