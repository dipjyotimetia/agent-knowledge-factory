package workflows_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

// 31-B: the sync workflow reconciles first, syncs each source on its own,
// continues after one source fails, and scans for drift last. It carries ids,
// counts and codes only.
func Test31BSyncWorkflowOrdersStepsAndIsolatesSourceFailures(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var a *workflows.SourceActivities
	var order []string
	env.OnActivity(a.ReconcileSources, mock.Anything, "ws").Return(func(context.Context, string) (sources.RegisterResult, error) {
		order = append(order, "reconcile")
		return sources.RegisterResult{Registered: 2, Revoked: 1}, nil
	})
	env.OnActivity(a.ListSources, mock.Anything, "ws").Return(func(context.Context, string) ([]string, error) {
		return []string{"alpha", "beta", "gamma"}, nil
	})
	var heartbeat time.Duration
	env.OnActivity(a.SyncSource, mock.Anything, "ws", mock.Anything, false).Return(func(ctx context.Context, _, id string, _ bool) (sources.Result, error) {
		order = append(order, "sync-"+id)
		heartbeat = activity.GetInfo(ctx).HeartbeatTimeout
		switch id {
		case "alpha":
			return sources.Result{SourceID: id, Outcome: "complete", Changes: 3, Snapshots: 3, Requests: 5}, nil
		case "beta":
			return sources.Result{}, temporal.NewNonRetryableApplicationError("source sync is not configured", "sources-config", errors.New("boom"))
		}
		return sources.Result{SourceID: id, Outcome: "partial", Code: "rate-limited", Pages: 1}, nil
	})
	env.OnActivity(a.ScanSourceDrift, mock.Anything, "ws").Return(func(context.Context, string) (discovery.DriftResult, error) {
		order = append(order, "drift")
		return discovery.DriftResult{ChangesRead: 3, CandidatesCreated: 1, BecameEligible: 1}, nil
	})
	env.ExecuteWorkflow(workflows.SyncSourcesWorkflow, workflows.SyncSourcesInput{WorkspaceID: "ws"})
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var res workflows.SyncSourcesResult
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatal(err)
	}
	if heartbeat <= 0 || heartbeat > time.Minute {
		t.Fatalf("source sync heartbeat timeout %s: a dead worker would hold the run for the full timeout", heartbeat)
	}
	want := []string{"reconcile", "sync-alpha", "sync-beta", "sync-gamma", "drift"}
	if len(order) != len(want) {
		t.Fatalf("order = %v", order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v", order)
		}
	}
	if res.Registered != 2 || res.Revoked != 1 || len(res.Sources) != 3 || res.Drift.CandidatesCreated != 1 {
		t.Fatalf("result = %+v", res)
	}
	if res.Sources[0].Outcome != "complete" || res.Sources[1].Outcome != "failed" || res.Sources[1].Code != "activity-failed" ||
		res.Sources[2].Code != "rate-limited" {
		t.Fatalf("per-source results = %+v", res.Sources)
	}
}

// A workspace the activities were not built for is refused without effect.
func Test31BSourceActivitiesRejectAnotherWorkspace(t *testing.T) {
	a := &workflows.SourceActivities{Syncer: &sources.Syncer{Workspace: "ws"}}
	if _, err := a.ReconcileSources(t.Context(), "other"); err == nil {
		t.Fatal("reconciled another workspace")
	}
	if _, err := a.SyncSource(t.Context(), "other", "x", true); err == nil {
		t.Fatal("synced another workspace")
	}
	if _, err := a.ListSources(t.Context(), "other"); err == nil {
		t.Fatal("listed another workspace")
	}
	if _, err := (&workflows.SourceActivities{}).ScanSourceDrift(t.Context(), "ws"); err == nil {
		t.Fatal("an unconfigured activity ran")
	}
}

// A cancelled sync run stops: the sources after the cancellation are not
// recorded as failed, and the workflow ends cancelled without a drift scan.
func TestSyncWorkflowStopsWhenCancelled(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var a *workflows.SourceActivities
	env.OnActivity(a.ReconcileSources, mock.Anything, "ws").Return(sources.RegisterResult{}, nil)
	env.OnActivity(a.ListSources, mock.Anything, "ws").Return([]string{"alpha", "beta"}, nil)
	var synced []string
	env.OnActivity(a.SyncSource, mock.Anything, "ws", mock.Anything, false).After(time.Minute).Return(func(_ context.Context, _, id string, _ bool) (sources.Result, error) {
		synced = append(synced, id)
		return sources.Result{SourceID: id, Outcome: "complete"}, nil
	})
	drift := false
	env.OnActivity(a.ScanSourceDrift, mock.Anything, "ws").Return(func(context.Context, string) (discovery.DriftResult, error) {
		drift = true
		return discovery.DriftResult{}, nil
	})
	env.RegisterDelayedCallback(env.CancelWorkflow, 30*time.Second)
	env.ExecuteWorkflow(workflows.SyncSourcesWorkflow, workflows.SyncSourcesInput{WorkspaceID: "ws"})
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); !temporal.IsCanceledError(err) {
		t.Fatalf("workflow error = %v, want cancelled", err)
	}
	if drift || len(synced) > 1 {
		t.Fatalf("synced %v, drift %v after cancellation", synced, drift)
	}
}
