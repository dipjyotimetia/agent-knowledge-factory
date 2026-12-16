package workflows

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestContinueAsNewCarriesBufferedRejection(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	activities := &InvestigationActivities{}
	env.OnActivity(activities.CheckInvestigationReview, mock.Anything, mock.Anything, false).
		Return(ReviewState{State: "review"}, nil).After(time.Minute).Once()
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalAttemptReview, false)
		env.SignalWorkflow(SignalAttemptReview, true)
		env.SetContinueAsNewSuggested(true)
	}, time.Second)
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{ReviewOnly: true})
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("expected continue as new: %v", err)
	}
	var next InvestigationRun
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &next); err != nil {
		t.Fatal(err)
	}
	if !next.RejectRequested {
		t.Fatal("buffered rejection lost on continuation")
	}
}

func TestReviewCheckEscalatesAfterRepeatedFailures(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	activities := &InvestigationActivities{}
	env := suite.NewTestWorkflowEnvironment()
	env.OnActivity(activities.CheckInvestigationReview, mock.Anything, mock.Anything, mock.Anything).Return(ReviewState{}, errors.New("review down"))
	env.OnActivity(activities.FailInvestigation, mock.Anything, mock.Anything).Return(nil)
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{ReviewOnly: true})
	if err := env.GetWorkflowError(); err == nil {
		t.Fatal("repeated review failures were ignored")
	}
}

func TestOpenRejectsProviderTokenBeforePullRequest(t *testing.T) {
	token := "ghs_" + strings.Repeat("a", 36)
	repo := publish.NewMemory("base", map[string]string{"guide.md": "clean text\n"})
	steps := &Steps{Publisher: repo}
	prepared := Prepared{
		GapID: "gap-1", Decision: "update", PropID: "prop-1", BaseSHA: "base",
		Files: map[string]string{"guide.md": "clean text\n"},
		Proposal: curator.Proposal{
			Decision: "update",
			Claims:   []curator.Claim{{Claim: "the dedupe key"}},
			Edits:    []curator.Edit{{Path: "guide.md", Old: "clean text", New: "clean text " + token}},
		},
	}
	err := (&InvestigationActivities{}).ensurePull(t.Context(), &attempt{steps: steps, in: investigation.Input{GapID: "gap-1", AttemptID: "prop-1"}}, prepared)
	if err == nil || !errors.Is(err, publication.ErrRejected) || !strings.Contains(err.Error(), "github-app-token") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("rejection included the token")
	}
	if _, ferr := repo.BranchFiles(t.Context(), "curator/prop-1"); ferr == nil {
		t.Fatal("fixture forge holds a pull request")
	}
}

func TestReviewCheckRefusedIdentityFailsAtOnce(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	activities := &InvestigationActivities{}
	env := suite.NewTestWorkflowEnvironment()
	env.OnGetVersion(reviewCheckRefusedChange, workflow.DefaultVersion, 1).Return(workflow.Version(1))
	checks := 0
	env.OnActivity(activities.CheckInvestigationReview, mock.Anything, mock.Anything, mock.Anything).Return(func(context.Context, investigation.Input, bool) (ReviewState, error) {
		checks++
		return ReviewState{}, temporal.NewNonRetryableApplicationError("investigation identity rejected", "identity", nil)
	})
	failed := 0
	env.OnActivity(activities.FailInvestigation, mock.Anything, mock.Anything).Return(func(context.Context, investigation.Input) error {
		failed++
		return nil
	})
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{ReviewOnly: true})
	if err := env.GetWorkflowError(); err == nil || checks != 1 || failed != 1 {
		t.Fatalf("err %v checks %d failed %d", err, checks, failed)
	}
}

func TestReviewCheckRefusedKeepsWaitingOnOldHistory(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	activities := &InvestigationActivities{}
	env := suite.NewTestWorkflowEnvironment()
	env.OnGetVersion(reviewCheckRefusedChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	checks := 0
	env.OnActivity(activities.CheckInvestigationReview, mock.Anything, mock.Anything, mock.Anything).Return(func(context.Context, investigation.Input, bool) (ReviewState, error) {
		checks++
		return ReviewState{}, temporal.NewNonRetryableApplicationError("investigation identity rejected", "identity", nil)
	})
	env.OnActivity(activities.FailInvestigation, mock.Anything, mock.Anything).Return(nil)
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{ReviewOnly: true})
	if err := env.GetWorkflowError(); err == nil || checks != 24 {
		t.Fatalf("err %v checks %d", err, checks)
	}
}
