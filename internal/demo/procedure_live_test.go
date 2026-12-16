package demo_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// Test30FLiveProcedureDiscoveryRestartAndReplay runs DiscoverLearningWorkflow on
// a real Temporal server with procedure mining on. A worker restart between two
// runs adds no candidate, gap or investigation, and the history replays
// deterministically with no run, actor or check reference in it. Workflow code is
// unchanged by procedure mining, so histories recorded before it still replay. It is
// skipped unless TEMPORAL_ADDRESS is set.
func Test30FLiveProcedureDiscoveryRestartAndReplay(t *testing.T) {
	address := testutil.TemporalAddress(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f := newProcedureFixture(t)
	f.ingest(f.runs...)
	var c client.Client
	var err error
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(2 * time.Second) {
		if c, err = client.Dial(client.Options{HostPort: address}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	defer c.Close()
	queue := "procedure-test-" + uuid.NewString()
	runOnce := func(id string) workflows.DiscoverResult {
		w := worker.New(c, queue, worker.Options{})
		w.RegisterWorkflow(workflows.DiscoverLearningWorkflow)
		w.RegisterActivity(&workflows.DiscoveryActivities{Service: f.discovery()})
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: queue},
			workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: f.ws})
		if err != nil {
			t.Fatal(err)
		}
		var res workflows.DiscoverResult
		if err := run.Get(ctx, &res); err != nil {
			t.Fatal(err)
		}
		replay23(ctx, t, c, id, workflows.DiscoverLearningWorkflow, "validate_event_schema", "ci-verify-1", "banking-qe", "event-verification")
		return res
	}
	first := runOnce("procedure-1-" + f.ws)
	if first.CandidatesCreated != 1 || first.BecameEligible != 1 || first.GapsCreated != 1 || first.Started != 1 {
		t.Fatalf("first = %+v", first)
	}
	second := runOnce("procedure-2-" + f.ws)
	if second.CandidatesCreated != 0 || second.GapsCreated != 0 || second.Started != 0 || second.Claimed != 0 {
		t.Fatalf("second = %+v", second)
	}
	if n := f.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, f.ws); n != 1 {
		t.Fatalf("gaps = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1 AND role='success'`, f.ws); n != 3 {
		t.Fatalf("links = %d", n)
	}
}
