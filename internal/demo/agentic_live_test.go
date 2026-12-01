package demo_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// 28-D live: a worker dies after the provider answered. Temporal retries the
// activity, the curator resumes from the ledger, a PR opens once, a human
// merge publishes it, and the workflow history holds identifiers only. The
// workflow code is unchanged, so the recorded history replays.
func Test28DLiveAgenticAttemptSurvivesACrashAndReplays(t *testing.T) {
	address := testutil.TemporalAddress(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	model := &scriptedModel{}
	f := newAgenticFixture(t, model, curator.Budget{MaxModelCalls: 4, MaxTokens: 20000},
		func(l curator.Ledger) curator.Ledger { return &failOnce{Ledger: l, key: "model:2"} })
	model.replies = []string{
		agenticReply("read_evidence", map[string]any{"id": readmeID}),
		agenticReply("propose_patch", f.proposeDraft()),
	}
	c, err := client.Dial(client.Options{HostPort: address})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	starter := workflows.AttemptStarter{Client: c, Store: f.store, Queue: workflows.AttemptQueue("kf28-live", f.ws)}
	w := worker.New(c, starter.Queue, worker.Options{})
	w.RegisterWorkflow(workflows.InvestigateGapWorkflowV2)
	w.RegisterWorkflow(workflows.DrainInvestigationsWorkflowV2)
	w.RegisterActivity(f.activities)
	if err = w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	if err = starter.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	var in investigation.Input
	await23(ctx, t, func() bool {
		in, err = f.store.Review(ctx, f.gap.ID)
		return err == nil
	})
	if in.AttemptID != f.in.AttemptID {
		t.Fatalf("attempt %s, want %s", in.AttemptID, f.in.AttemptID)
	}
	if model.callCount() != 3 {
		t.Fatalf("provider calls = %d: one read, one answer lost to the crash, one repeat", model.callCount())
	}
	if n := f.count(`SELECT model_calls FROM curator_budgets WHERE workspace_id=$1`, f.ws); n != 3 {
		t.Fatalf("budget counted %d calls", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND kind='model' AND outcome='ok'`, f.ws); n != 2 {
		t.Fatalf("completed model steps = %d", n)
	}
	if _, err = f.forge.PullRequest(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = f.forge.PullRequest(ctx, 2); err == nil {
		t.Fatal("a second pull request was opened")
	}
	if _, err = f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	id := investigation.WorkflowID(in)
	if err = c.SignalWorkflow(ctx, id, "", workflows.SignalAttemptReview, false); err != nil {
		t.Fatal(err)
	}
	if err = c.GetWorkflow(ctx, id, "").Get(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := f.gapStore.Status(ctx, f.ws, f.gap.ID)
	if err != nil || (current.State != domain.StatePublished && current.State != domain.StateVerified) {
		t.Fatalf("gap %+v %v", current, err)
	}
	prompts := model.allPrompts()
	replay23(ctx, t, c, id, workflows.InvestigateGapWorkflowV2, gapObservedCanary, "deduplicate by `eventId`", strings.TrimSpace(prompts[:40]))
}
