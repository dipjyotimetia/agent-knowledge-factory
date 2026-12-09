package workflows

import (
	"context"
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Discovery run bounds. One workflow run makes at most MaxDiscoverScansPerRun
// scan calls, so its history stays small. If unread events remain it continues
// as new, and one chain stops after MaxDiscoverScansPerChain calls. The next
// scheduled run resumes from the stored checkpoint.
const (
	MaxDiscoverScansPerRun   = 5
	MaxDiscoverScansPerChain = 50
)

// DiscoverInput starts or continues a discovery run for one workspace. The
// checkpoint is stored in PostgreSQL and is authoritative. Checkpoint here is
// the cursor the previous run of this chain reached, carried so the history
// shows progress. It never overrides the stored position.
type DiscoverInput struct {
	WorkspaceID string
	Checkpoint  string
	// Scans counts scan calls made earlier in this chain.
	Scans int
}

// DiscoverResult is the counts a run produced. It holds no event, run or
// candidate content.
type DiscoverResult struct {
	Scans             int
	EventsRead        int
	CandidatesCreated int
	BecameEligible    int
	Claimed           int
	GapsCreated       int
	Started           int
	Failed            int
	Backlog           int
	Expired           int
	Paused            bool
	More              bool
	Checkpoint        string
}

func discoveryActivityOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 4 * time.Minute, HeartbeatTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 30 * time.Second, MaximumAttempts: 4,
			NonRetryableErrorTypes: []string{"learning-config"},
		},
	})
}

// DiscoverLearningWorkflow scans new experience, links eligible candidates to
// gaps through the outbox and retires stale candidates. It holds only the
// workspace ID, counts and a cursor string. Every read and write happens in an
// activity, so the workflow is deterministic. A failed scan fails the run
// before anything is dispatched, and the checkpoint stays where it was.
func DiscoverLearningWorkflow(ctx workflow.Context, in DiscoverInput) (DiscoverResult, error) {
	ctx = discoveryActivityOptions(ctx)
	var activities *DiscoveryActivities
	out := DiscoverResult{Checkpoint: in.Checkpoint}
	for out.Scans < MaxDiscoverScansPerRun {
		var scan discovery.ScanResult
		if err := workflow.ExecuteActivity(ctx, activities.ScanExperience, in.WorkspaceID).Get(ctx, &scan); err != nil {
			return out, err
		}
		out.Scans++
		out.EventsRead += scan.EventsRead
		out.CandidatesCreated += scan.CandidatesCreated
		out.BecameEligible += scan.BecameEligible
		out.More, out.Checkpoint = scan.More, scan.Cursor
		if !scan.More {
			break
		}
	}
	var dispatch discovery.DispatchResult
	if err := workflow.ExecuteActivity(ctx, activities.DispatchLearning, in.WorkspaceID).Get(ctx, &dispatch); err != nil {
		return out, err
	}
	out.Claimed, out.GapsCreated, out.Started, out.Failed = dispatch.Claimed, dispatch.Created, dispatch.Started, dispatch.Failed
	out.Backlog, out.Paused = dispatch.Backlog, dispatch.Paused
	var expired discovery.ExpireResult
	if err := workflow.ExecuteActivity(ctx, activities.ExpireLearning, in.WorkspaceID).Get(ctx, &expired); err != nil {
		return out, err
	}
	out.Expired = expired.Expired
	var mined int
	if err := workflow.ExecuteActivity(ctx, activities.MineHumanSteering, in.WorkspaceID).Get(ctx, &mined); err != nil {
		return out, err
	}
	if out.More && in.Scans+out.Scans < MaxDiscoverScansPerChain {
		return out, workflow.NewContinueAsNewError(ctx, DiscoverLearningWorkflow,
			DiscoverInput{WorkspaceID: in.WorkspaceID, Checkpoint: out.Checkpoint, Scans: in.Scans + out.Scans})
	}
	return out, nil
}

// DiscoveryActivities runs discovery steps. The worker builds Service with the
// application database role, the gap intake service and the canonical
// investigation starter.
type DiscoveryActivities struct {
	Service *discovery.Service
}

func (a *DiscoveryActivities) check(workspace string) error {
	if a == nil || a.Service == nil || a.Service.WorkspaceID == "" || workspace != a.Service.WorkspaceID {
		return temporal.NewNonRetryableApplicationError("learning discovery workspace rejected", "learning-config", nil)
	}
	return nil
}

// ScanExperience reads the next bounded part of the experience stream.
func (a *DiscoveryActivities) ScanExperience(ctx context.Context, workspace string) (discovery.ScanResult, error) {
	if err := a.check(workspace); err != nil {
		return discovery.ScanResult{}, err
	}
	var res discovery.ScanResult
	err := heartbeatWhile(ctx, 10*time.Second, func(ctx context.Context) error {
		var err error
		res, err = a.Service.Scan(ctx)
		return err
	})
	return res, discoveryError(err)
}

// DispatchLearning recovers, claims and completes candidate-to-gap links.
func (a *DiscoveryActivities) DispatchLearning(ctx context.Context, workspace string) (discovery.DispatchResult, error) {
	if err := a.check(workspace); err != nil {
		return discovery.DispatchResult{}, err
	}
	var res discovery.DispatchResult
	err := heartbeatWhile(ctx, 10*time.Second, func(ctx context.Context) error {
		var err error
		res, err = a.Service.Dispatch(ctx)
		return err
	})
	return res, discoveryError(err)
}

// ExpireLearning retires candidates past their window and grace.
func (a *DiscoveryActivities) ExpireLearning(ctx context.Context, workspace string) (discovery.ExpireResult, error) {
	if err := a.check(workspace); err != nil {
		return discovery.ExpireResult{}, err
	}
	var res discovery.ExpireResult
	err := heartbeatWhile(ctx, 10*time.Second, func(ctx context.Context) error {
		var err error
		res, err = a.Service.Expire(ctx)
		return err
	})
	return res, discoveryError(err)
}

// MineHumanSteering files at most one skill proposal from sanitised human
// steering. The skill always needs a person. A workspace mismatch is refused.
func (a *DiscoveryActivities) MineHumanSteering(ctx context.Context, workspace string) (int, error) {
	if err := a.check(workspace); err != nil {
		return 0, err
	}
	var n int
	err := heartbeatWhile(ctx, 10*time.Second, func(ctx context.Context) error {
		var err error
		n, err = a.Service.MineSteering(ctx)
		return err
	})
	return n, discoveryError(err)
}

// discoveryError hides driver and SQL text from workflow history. A
// configuration problem is not retried. A moved checkpoint and every other
// failure are, within the retry policy.
func discoveryError(err error) error {
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, discovery.ErrDisabled), errors.Is(err, discovery.ErrNotConfigured):
		return temporal.NewNonRetryableApplicationError("learning discovery is not configured", "learning-config", nil)
	case errors.Is(err, discovery.ErrStaleCheckpoint):
		return temporal.NewApplicationError("detector checkpoint moved", "retryable")
	}
	return temporal.NewApplicationError("learning discovery step incomplete", "retryable")
}

// DiscoveryScheduleID is the stable schedule and workflow ID of a workspace.
func DiscoveryScheduleID(workspace string) string { return "akf-discovery-" + workspace }

// DiscoverySchedule is the schedule that evaluates a workspace every interval.
// Overlapping runs are skipped, so a slow run never stacks up.
func DiscoverySchedule(workspace, queue string, every time.Duration) client.ScheduleOptions {
	id := DiscoveryScheduleID(workspace)
	return client.ScheduleOptions{
		ID: id, Overlap: enums.SCHEDULE_OVERLAP_POLICY_SKIP,
		Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: every}}},
		Action: &client.ScheduleWorkflowAction{
			ID: id, Workflow: DiscoverLearningWorkflow, TaskQueue: queue, Args: []any{DiscoverInput{WorkspaceID: workspace}},
		},
	}
}
