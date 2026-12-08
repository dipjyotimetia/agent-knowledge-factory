package workflows

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

// Preparation runs the curator, whose wall budget may be up to the 10 minute
// maximum of curation.max_wall_time, so its activity timeout must exceed it.
// The failure record outlasts an outage.
func TestPrepareAndFailTimeoutsCoverTheirWork(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	activities := &InvestigationActivities{}
	var prepare, fail activity.Info
	env.OnActivity(activities.PrepareInvestigation, mock.Anything, mock.Anything).Return(func(ctx context.Context, _ investigation.Input) (bool, error) {
		prepare = activity.GetInfo(ctx)
		return false, errors.New("evidence store down")
	})
	env.OnActivity(activities.FailInvestigation, mock.Anything, mock.Anything).Return(func(ctx context.Context, _ investigation.Input) error {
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
