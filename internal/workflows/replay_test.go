package workflows

import (
	"log/slog"
	"path/filepath"
	"testing"

	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
)

// replayWorkflows is every workflow the worker registers. A workflow added
// to cmd/factory-worker belongs here too, with recorded histories.
func replayWorkflows() []any {
	return []any{
		InvestigateGapWorkflow,
		DrainInvestigationsWorkflow,
		RetainWorkspaceWorkflow,
		ReembedWorkspaceWorkflow,
		DiscoverLearningWorkflow,
		SyncSourcesWorkflow,
	}
}

// TestReplayRecordedHistories replays every recorded workflow history
// against the current workflow code. A failure means a change would break
// executions that are already running: guard it with workflow.GetVersion,
// then record a new history beside the old one (see
// testdata/histories/README.md). It needs no database and no server.
func TestReplayRecordedHistories(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "histories", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no recorded histories under testdata/histories")
	}
	replayer := worker.NewWorkflowReplayer()
	for _, fn := range replayWorkflows() {
		replayer.RegisterWorkflow(fn)
	}
	logger := tlog.NewStructuredLogger(slog.New(slog.DiscardHandler))
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			if err := replayer.ReplayWorkflowHistoryFromJSONFile(logger, file); err != nil {
				t.Fatal(err)
			}
		})
	}
}
