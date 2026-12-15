# Recorded workflow histories

`TestReplayRecordedHistories` (`../../replay_test.go`) replays every
`*.json` history here against the current workflow code. It needs no database
and no Temporal server, so it runs in every `go test` of the package and in
`make check`. A failure means the change would break executions that are
already running.

## When it fails

1. Guard the change with `workflow.GetVersion` (see `../../CLAUDE.md`) so old
   histories take the old path.
2. Record new histories (below) and commit them beside the old ones. Do not
   delete or overwrite a history while executions recorded on that code may
   still run. Removing one is only safe once no such execution remains.

## Recording

The recorder runs each workflow on a throwaway dev server with stub
activities registered under the real activity names, so it needs no database,
forge or model, and every input is synthetic.

```sh
temporal server start-dev --headless &
AKF_RECORD_HISTORIES=1 TEMPORAL_ADDRESS=127.0.0.1:7233 \
  go test -count=1 -run TestRecordReplayHistories ./internal/workflows/
```

It writes one file per scenario, replacing files of the same name. To keep a
history for code that is still running, rename the old file first (for
example with a date suffix). A new workflow goes into `replayWorkflows` and
gets its own scenarios in `replay_record_test.go`.
