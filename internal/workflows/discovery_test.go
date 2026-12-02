package workflows_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// Test27CWorkflowOrdersScanDispatchExpireAndStopsWhenDrained: the workflow
// scans until the stream is drained, then dispatches, then expires, and ends
// without continuing.
func Test27CWorkflowOrdersScanDispatchExpireAndStopsWhenDrained(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var a *workflows.DiscoveryActivities
	var order []string
	scans := 0
	env.OnActivity(a.ScanExperience, mock.Anything, "ws").Return(func(context.Context, string) (discovery.ScanResult, error) {
		order = append(order, "scan")
		scans++
		return discovery.ScanResult{EventsRead: 10, CandidatesCreated: 1, More: scans < 3, Cursor: "c" + string(rune('0'+scans))}, nil
	})
	env.OnActivity(a.DispatchLearning, mock.Anything, "ws").Return(func(context.Context, string) (discovery.DispatchResult, error) {
		order = append(order, "dispatch")
		return discovery.DispatchResult{Claimed: 1, Created: 1, Started: 1}, nil
	})
	env.OnActivity(a.ExpireLearning, mock.Anything, "ws").Return(func(context.Context, string) (discovery.ExpireResult, error) {
		order = append(order, "expire")
		return discovery.ExpireResult{Expired: 2}, nil
	})
	env.OnGetVersion("human-steering", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env.ExecuteWorkflow(workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: "ws"})
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var res workflows.DiscoverResult
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatal(err)
	}
	want := []string{"scan", "scan", "scan", "dispatch", "expire"}
	if len(order) != len(want) {
		t.Fatalf("order = %v", order)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v", order)
		}
	}
	if res.Scans != 3 || res.EventsRead != 30 || res.Started != 1 || res.Expired != 2 || res.More || res.Checkpoint != "c3" {
		t.Fatalf("result = %+v", res)
	}
}

// Test27CWorkflowIsBoundedAndContinuesAsNew: a stream that never drains makes
// five scans, dispatches once, and continues as new carrying the checkpoint and
// scan count. The chain ends at the chain bound, so history never grows without
// limit.
func Test27CWorkflowIsBoundedAndContinuesAsNew(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var a *workflows.DiscoveryActivities
	var mu sync.Mutex
	scans, dispatches := 0, 0
	env.OnActivity(a.ScanExperience, mock.Anything, "ws").Return(func(context.Context, string) (discovery.ScanResult, error) {
		mu.Lock()
		defer mu.Unlock()
		scans++
		return discovery.ScanResult{More: true, Cursor: "cursor"}, nil
	})
	env.OnActivity(a.DispatchLearning, mock.Anything, "ws").Return(func(context.Context, string) (discovery.DispatchResult, error) {
		mu.Lock()
		defer mu.Unlock()
		dispatches++
		return discovery.DispatchResult{}, nil
	})
	env.OnActivity(a.ExpireLearning, mock.Anything, "ws").Return(discovery.ExpireResult{}, nil)
	env.OnGetVersion("human-steering", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env.ExecuteWorkflow(workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: "ws", Scans: 10})
	err := env.GetWorkflowError()
	if err == nil || !workflow.IsContinueAsNewError(err) {
		t.Fatalf("error = %v, want continue as new", err)
	}
	if scans != workflows.MaxDiscoverScansPerRun || dispatches != 1 {
		t.Fatalf("scans=%d dispatches=%d", scans, dispatches)
	}
	// Near the chain bound the run ends instead of continuing.
	env2 := suite.NewTestWorkflowEnvironment()
	env2.OnActivity(a.ScanExperience, mock.Anything, "ws").Return(discovery.ScanResult{More: true, Cursor: "cursor"}, nil)
	env2.OnActivity(a.DispatchLearning, mock.Anything, "ws").Return(discovery.DispatchResult{}, nil)
	env2.OnActivity(a.ExpireLearning, mock.Anything, "ws").Return(discovery.ExpireResult{}, nil)
	env2.OnGetVersion("human-steering", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env2.ExecuteWorkflow(workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: "ws", Scans: workflows.MaxDiscoverScansPerChain - 1})
	if err := env2.GetWorkflowError(); err != nil {
		t.Fatalf("chain end: %v", err)
	}
}

// Test27CFailedScanStopsBeforeDispatch: a scan that fails after its retries
// fails the run and dispatches nothing.
func Test27CFailedScanStopsBeforeDispatch(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var a *workflows.DiscoveryActivities
	env.OnActivity(a.ScanExperience, mock.Anything, "ws").Return(discovery.ScanResult{}, temporal.NewNonRetryableApplicationError("down", "learning-config", nil))
	dispatches := 0
	env.OnActivity(a.DispatchLearning, mock.Anything, "ws").Return(func(context.Context, string) (discovery.DispatchResult, error) {
		dispatches++
		return discovery.DispatchResult{}, nil
	})
	env.OnGetVersion("human-steering", workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
	env.ExecuteWorkflow(workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: "ws"})
	if env.GetWorkflowError() == nil {
		t.Fatal("workflow succeeded after a failed scan")
	}
	if dispatches != 0 {
		t.Fatalf("dispatched %d times after a failed scan", dispatches)
	}
}

// Test27CScheduleSkipsOverlapAndUsesTheInterval pins the schedule contract.
func Test27CScheduleSkipsOverlapAndUsesTheInterval(t *testing.T) {
	opts := workflows.DiscoverySchedule("banking-demo", "queue-v2", 15*time.Minute)
	if opts.ID != "akf-discovery-banking-demo" || opts.Overlap != enums.SCHEDULE_OVERLAP_POLICY_SKIP ||
		len(opts.Spec.Intervals) != 1 || opts.Spec.Intervals[0].Every != 15*time.Minute {
		t.Fatalf("schedule = %+v", opts)
	}
	action, ok := opts.Action.(*client.ScheduleWorkflowAction)
	if !ok || action.TaskQueue != "queue-v2" || len(action.Args) != 1 {
		t.Fatalf("action = %+v", opts.Action)
	}
	if in, ok := action.Args[0].(workflows.DiscoverInput); !ok || in.WorkspaceID != "banking-demo" {
		t.Fatalf("input = %+v", action.Args[0])
	}
}

// Test27CActivitiesRejectAnotherWorkspace: an activity bound to one workspace
// never runs for another, so an input cannot redirect the detector.
func Test27CActivitiesRejectAnotherWorkspace(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	a := &workflows.DiscoveryActivities{Service: &discovery.Service{WorkspaceID: "ws-a"}}
	env.RegisterActivity(a)
	_, err := env.ExecuteActivity(a.ScanExperience, "ws-b")
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || !app.NonRetryable() || app.Type() != "learning-config" {
		t.Fatalf("error = %v", err)
	}
}

type recordingStarter struct {
	mu  sync.Mutex
	ids []string
}

func (s *recordingStarter) StartInvestigation(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, id)
	return nil
}

// Test27CWorkflowRunsTheRealDetectorAgainstPostgres runs the workflow in the
// Temporal test environment with real activities over PostgreSQL: events in,
// one candidate, one gap, one started investigation, and a second run that
// changes nothing.
func Test27CWorkflowRunsTheRealDetectorAgainstPostgres(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "wf-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	exp := experience.NewService(app, config.Experience{Enabled: true, RateEventsPerMinute: 100000})
	exp.Clock = func() time.Time { return learningtest.Base.Add(6 * time.Hour) }
	for _, run := range learningtest.Named("three-stale-refs").Runs {
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes("")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := exp.IngestNative(context.Background(), auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: run.Actor}, raw); err != nil {
			t.Fatal(err)
		}
	}
	starter := &recordingStarter{}
	svc := discovery.New(app, ws, config.Learning{DiscoveryEnabled: true})
	svc.Gaps, svc.Starter = gaps.NewService(app), starter
	svc.Clock = func() time.Time { return learningtest.Base.Add(7 * time.Hour) }

	run := func() workflows.DiscoverResult {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		env.RegisterActivity(&workflows.DiscoveryActivities{Service: svc})
		env.ExecuteWorkflow(workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: ws})
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		var res workflows.DiscoverResult
		if err := env.GetWorkflowResult(&res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := run()
	if first.CandidatesCreated != 1 || first.BecameEligible != 1 || first.Claimed != 1 || first.GapsCreated != 1 || first.Started != 1 || first.More {
		t.Fatalf("first = %+v", first)
	}
	second := run()
	if second.CandidatesCreated != 0 || second.Claimed != 0 || second.GapsCreated != 0 || second.Started != 0 {
		t.Fatalf("second = %+v", second)
	}
	if len(starter.ids) != 1 {
		t.Fatalf("investigations started = %v", starter.ids)
	}
	var gapID string
	err := app.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id::text FROM gap_reports WHERE workspace_id=$1`, ws).Scan(&gapID)
	})
	if err != nil || gapID != starter.ids[0] {
		t.Fatalf("gap = %s starts = %v err=%v", gapID, starter.ids, err)
	}
}
