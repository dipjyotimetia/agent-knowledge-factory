package demo_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// liveScenarios are the scenarios re-run on a live Temporal server when
// TEMPORAL_ADDRESS is set: A (a worker restart at the review boundary and a
// replay of the workflow history) and E (the secret sentinel and the injected
// text are searched for in the workflow history).
var liveScenarios = []string{"A", "E"}

// liveTemporal is a connection to a live Temporal server.
type liveTemporal struct {
	c client.Client
}

// executeScenarioLive runs a scenario with its investigation workflows on a live
// Temporal server and the real PostgreSQL. It is skipped unless TEMPORAL_ADDRESS
// is set, and the CI job that sets it fails when this test is skipped.
func executeScenarioLive(t *testing.T, id string) showcase.ScenarioResult {
	t.Helper()
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("TEMPORAL_ADDRESS is unset")
	}
	c, err := client.Dial(client.Options{HostPort: address})
	if err != nil {
		t.Fatalf("temporal: %v", err)
	}
	defer c.Close()
	return executeScenarioWith(t, id, func(r *showRig) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		t.Cleanup(cancel)
		r.ctx = ctx
		r.live = &liveTemporal{c: c}
	})
}

// investigateLive is investigate on a live server. The workflow runs on a worker
// that is stopped at the review boundary, and a second worker with a new
// database pool takes over, as after a process restart. The recorded history is
// then replayed and searched for private material.
func (r *showRig) investigateLive(in investigation.Input, review func()) error {
	r.t.Helper()
	c, ctx := r.live.c, r.ctx
	queue := "demo-v2-" + uuid.NewString()
	start := func(acts *workflows.InvestigationActivities) worker.Worker {
		w := worker.New(c, queue, worker.Options{})
		w.RegisterWorkflow(workflows.InvestigateGapWorkflowV2)
		w.RegisterActivity(acts)
		if err := w.Start(); err != nil {
			r.t.Fatal(err)
		}
		return w
	}
	w := start(r.acts)
	running := true
	defer func() {
		if running {
			w.Stop()
		}
	}()
	id := investigation.WorkflowID(in)
	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: queue}, workflows.InvestigateGapWorkflowV2, workflows.InvestigationRun{Input: in})
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- run.Get(ctx, nil) }()
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for waiting := true; waiting; {
		select {
		case err := <-done: // the investigation ended without a review stage
			r.replayHistory(id)
			return err
		case <-ticker.C:
			if _, err := r.store.Review(ctx, in.GapID); err == nil {
				waiting = false
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	w.Stop()
	running = false
	db2, err := postgres.Open(ctx, testutil.AppDSN())
	if err != nil {
		return err
	}
	defer db2.Close()
	restarted := *r.acts
	restarted.Steps.DB = db2
	restarted.Store.DB = db2
	w = start(&restarted)
	running = true
	review()
	if err := c.SignalWorkflow(ctx, id, "", workflows.SignalAttemptReview, false); err != nil {
		return err
	}
	err = <-done
	r.replayHistory(id)
	return err
}

// replayHistory replays the recorded workflow history deterministically and
// fails when it holds private material or grows past the size budget.
func (r *showRig) replayHistory(id string) {
	r.t.Helper()
	replay23(r.ctx, r.t, r.live.c, id, workflows.InvestigateGapWorkflowV2, secretSentinel, injectedSlack, injectedNotion, "movementId")
}

// 38-G and 38-H: the showcase scenarios whose durable boundaries matter are run on
// a live Temporal server. It is skipped unless TEMPORAL_ADDRESS is set.
func Test38GLiveTemporalScenarios(t *testing.T) {
	if os.Getenv("TEMPORAL_ADDRESS") == "" {
		t.Skip("TEMPORAL_ADDRESS is unset")
	}
	for _, id := range liveScenarios {
		t.Run("live-"+id, func(t *testing.T) {
			res := executeScenarioLive(t, id)
			if res.Status != showcase.StatusPassed {
				t.Fatalf("live scenario %s %s: %v", id, res.Status, res.Failures)
			}
		})
	}
}
