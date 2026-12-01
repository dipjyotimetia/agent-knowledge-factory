package workflows

import (
	"context"
	"errors"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// WorkflowID is the V1 workflow id for one gap.
//
// Deprecated: investigations now use investigation.WorkflowID. This name stays
// so an in-flight V1 history can be identified.
func WorkflowID(workspace, gapID string) string {
	return "curate-" + workspace + "-" + gapID
}

// Starter starts TriageGapWorkflow once per investigation.
//
// Deprecated: new intake uses AttemptStarter.
type Starter interface {
	StartInvestigation(ctx context.Context, gapID string) error
}

// TemporalStarter talks to a Temporal frontend.
//
// Deprecated: the worker starts InvestigateGapWorkflowV2 through AttemptStarter.
type TemporalStarter struct {
	Client    client.Client
	Queue     string
	Workspace string
}

// StartInvestigation is a no-op when that workflow is already running.
//
// Deprecated: see TemporalStarter.
func (t TemporalStarter) StartInvestigation(ctx context.Context, gapID string) error {
	if t.Client == nil {
		return errors.New("temporal client is not configured")
	}
	queue := t.Queue
	if queue == "" {
		queue = "knowledge-curator"
	}
	_, err := t.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                    WorkflowID(t.Workspace, gapID),
		TaskQueue:             queue,
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
	}, TriageGapWorkflow, Input{GapID: gapID})
	return ignoreAlreadyStarted(err)
}

// DialStarter connects to Temporal. The caller closes the client on process exit.
//
// Deprecated: factory-worker dials Temporal for the V2 worker, not this starter.
func DialStarter(cfg TemporalConfig, queue, workspace string) (TemporalStarter, client.Client, error) {
	c, err := Dial(cfg)
	if err != nil {
		return TemporalStarter{}, nil, err
	}
	return TemporalStarter{Client: c, Queue: queue, Workspace: workspace}, c, nil
}

// TriageGapWorkflow proposes a change and waits for a human review signal.
// Model calls and GitHub calls stay in activities. GetVersion("review-wait")
// stays so a recorded history replays.
//
// Deprecated: new gaps use InvestigateGapWorkflowV2.
func TriageGapWorkflow(ctx workflow.Context, in Input) (Result, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumAttempts: 3},
	})
	_ = workflow.GetVersion(ctx, "review-wait", workflow.DefaultVersion, 1)
	var steps *Steps
	var prepared Prepared
	if err := workflow.ExecuteActivity(ctx, steps.Prepare, in.GapID).Get(ctx, &prepared); err != nil {
		return Result{}, err
	}
	if prepared.PropID == "" || (prepared.Decision != "update" && prepared.Decision != "create-skill") {
		return Result{Decision: prepared.Decision, State: prepared.State}, nil
	}
	var opened Opened
	if err := workflow.ExecuteActivity(ctx, steps.Open, prepared).Get(ctx, &opened); err != nil {
		return Result{}, err
	}
	var signal ReviewSignal
	for {
		workflow.GetSignalChannel(ctx, SignalReview).Receive(ctx, &signal)
		if signal.HeadChanged && !signal.Merged && !signal.Rejected {
			if err := workflow.ExecuteActivity(ctx, steps.Revalidate, opened).Get(ctx, nil); err != nil {
				return Result{}, err
			}
			continue
		}
		break
	}
	var published Published
	if err := workflow.ExecuteActivity(ctx, steps.Publish, opened, signal).Get(ctx, &published); err != nil {
		return Result{}, err
	}
	return Result{
		Decision:  prepared.Decision,
		State:     published.State,
		Published: published.Published,
		Revision:  published.Revision,
		PRURL:     opened.URL,
	}, nil
}

// DrainOpenWorkflow refetches evidence and proposes for gaps that are still new or triaged.
// A second start for the same gap is ignored by Prepare and Open.
//
// Deprecated: DrainInvestigationsWorkflowV2 schedules the canonical investigation.
func DrainOpenWorkflow(ctx workflow.Context) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
	})
	var steps *Steps
	if err := workflow.ExecuteActivity(ctx, steps.RefreshEvidence).Get(ctx, nil); err != nil {
		return err
	}
	if err := workflow.ExecuteActivity(ctx, steps.RaiseContradictions).Get(ctx, nil); err != nil {
		return err
	}
	var ids []string
	if err := workflow.ExecuteActivity(ctx, steps.ListOpen).Get(ctx, &ids); err != nil {
		return err
	}
	for _, id := range ids {
		var prepared Prepared
		if err := workflow.ExecuteActivity(ctx, steps.Prepare, id).Get(ctx, &prepared); err != nil {
			return err
		}
		if prepared.PropID == "" {
			continue
		}
		if err := workflow.ExecuteActivity(ctx, steps.Open, prepared).Get(ctx, nil); err != nil {
			return err
		}
	}
	return nil
}
