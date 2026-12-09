package workflows

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

// Preparation runs the curator, whose wall budget may be up to the 10 minute
// maximum of curation.max_wall_time, so its activity timeout must exceed it.
// The failure record outlasts an outage. An infrastructure failure is
// recorded as transient, so the gap is not failed.
func TestPrepareAndFailTimeoutsCoverTheirWork(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	activities := &InvestigationActivities{}
	var prepare, fail activity.Info
	env.OnActivity(activities.PrepareInvestigation, mock.Anything, mock.Anything).Return(func(ctx context.Context, _ investigation.Input) (bool, error) {
		prepare = activity.GetInfo(ctx)
		return false, errors.New("evidence store down")
	})
	env.OnActivity(activities.FailInvestigationTransient, mock.Anything, mock.Anything).Return(func(ctx context.Context, _ investigation.Input) error {
		fail = activity.GetInfo(ctx)
		return nil
	})
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{})
	if err := env.GetWorkflowError(); err == nil {
		t.Fatal("a failed preparation succeeded")
	}
	if prepare.StartToCloseTimeout <= 10*time.Minute {
		t.Fatalf("prepare timeout %s does not cover the wall budget", prepare.StartToCloseTimeout)
	}
	if fail.ScheduleToCloseTimeout < time.Hour {
		t.Fatalf("failure record gives up after %s", fail.ScheduleToCloseTimeout)
	}
}

// Opening evaluates the candidate tree with the release gate and then talks
// to the forge, so it gets the long timeout. A deterministic rejection fails
// the attempt and its gap.
func TestOpenTimeoutCoversTheReleaseGateAndAVerdictFails(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	activities := &InvestigationActivities{}
	var open activity.Info
	env.OnActivity(activities.PrepareInvestigation, mock.Anything, mock.Anything).Return(true, nil)
	env.OnActivity(activities.OpenInvestigation, mock.Anything, mock.Anything).Return(func(ctx context.Context, _ investigation.Input) error {
		open = activity.GetInfo(ctx)
		return temporal.NewNonRetryableApplicationError("investigation validation rejected", "validation", nil)
	})
	failed, transient := 0, 0
	env.OnActivity(activities.FailInvestigation, mock.Anything, mock.Anything).Return(func(context.Context, investigation.Input) error { failed++; return nil })
	env.OnActivity(activities.FailInvestigationTransient, mock.Anything, mock.Anything).Return(func(context.Context, investigation.Input) error { transient++; return nil })
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{})
	if err := env.GetWorkflowError(); err == nil {
		t.Fatal("a rejected open succeeded")
	}
	if open.StartToCloseTimeout < 15*time.Minute {
		t.Fatalf("open timeout %s does not cover an evaluation", open.StartToCloseTimeout)
	}
	if failed != 1 || transient != 0 {
		t.Fatalf("verdict recorded failed=%d transient=%d", failed, transient)
	}
}

// Error types decide whether a failure is a verdict. Timeouts, outages,
// permission problems and an exhausted step budget are not.
func TestDeterministicFailureTypes(t *testing.T) {
	for typ, want := range map[string]bool{"validation": true, "identity": true, "workspace_refused": true, "forge-rejected": true,
		"retryable": false, "rate-limited": false, "permission": false, "budget": false} {
		if got := deterministic(temporal.NewApplicationError("x", typ)); got != want {
			t.Errorf("%s: deterministic=%t", typ, got)
		}
	}
	if deterministic(errors.New("plain")) || deterministic(nil) {
		t.Error("an untyped error is a verdict")
	}
	if got := safeActivityError(t.Context(), investigation.ErrBudget); deterministic(got) {
		t.Error("an exhausted step budget fails the gap")
	}
}

// A context.Canceled passes through only when the activity itself was
// cancelled. An inner call cancelled while the activity is alive is retried,
// so Temporal does not record a live activity as cancelled.
func TestSafeActivityErrorPassesCancelOnlyForADoneContext(t *testing.T) {
	inner := fmt.Errorf("model call: %w", context.Canceled)
	got := safeActivityError(t.Context(), inner)
	var app *temporal.ApplicationError
	if !errors.As(got, &app) || app.Type() != "retryable" || app.NonRetryable() {
		t.Fatalf("a cancel under a live activity was not retryable: %v", got)
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if got := safeActivityError(done, inner); !errors.Is(got, context.Canceled) {
		t.Fatalf("a cancelled activity lost its cancellation: %v", got)
	}
}
