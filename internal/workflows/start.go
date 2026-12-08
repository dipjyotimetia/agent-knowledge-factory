package workflows

import (
	"context"
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

func ignoreAlreadyStarted(err error) error {
	var already *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &already) {
		return nil
	}
	return err
}

// AttemptStarter enqueues and dispatches durable investigation attempts.
type AttemptStarter struct {
	Client client.Client
	Queue  string
	Store  investigation.Store
}

func AttemptQueue(configured, workspace string) string {
	if configured == "" {
		configured = "knowledge-curator"
	}
	return configured + "-" + workspace
}

func (t AttemptStarter) StartInvestigation(ctx context.Context, gapID string) error {
	_, err := t.Store.Enqueue(ctx, gapID)
	if errors.Is(err, investigation.ErrTerminal) {
		return nil
	}
	return err
}

// Dispatch is safe across replicas because Temporal runs one workflow per
// attempt ID at a time. An attempt ID is reused only after its previous
// workflow failed, was cancelled, terminated or timed out: that is how an
// operator retry of a pending pull request (Store.RetryPendingPR) runs again.
// A completed workflow is never started twice.
func (t AttemptStarter) Dispatch(ctx context.Context) error {
	inputs, err := t.Store.Starts(ctx)
	if err != nil {
		return err
	}
	for _, in := range inputs {
		attempt, err := t.Store.Get(ctx, in)
		if err != nil {
			return err
		}
		_, err = t.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: investigation.WorkflowID(in), TaskQueue: t.Queue,
			WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY,
		}, InvestigateGapWorkflow, InvestigationRun{Input: in, ReviewOnly: attempt.State == "review" || attempt.State == "parked"})
		if err = ignoreAlreadyStarted(err); err != nil {
			return err
		}
		if err = t.Store.Started(ctx, in); err != nil {
			return err
		}
	}
	return nil
}

// Reconcile ends attempts whose workflow closed without ending them, for
// example after the failure-recording activity itself ran out of retries, or
// after an operator terminated the workflow. Such an attempt would otherwise
// stay running, hold a queue slot and block its gap forever. The attempt is
// ended as failed (cancelled when the workflow was cancelled or terminated),
// and Store.End keeps the pending pull request record when one may exist.
// An attempt whose workflow is still running, or whose state cannot be read,
// is left alone.
func (t AttemptStarter) Reconcile(ctx context.Context) error {
	inputs, err := t.Store.Live(ctx)
	if err != nil {
		return err
	}
	for _, in := range inputs {
		desc, err := t.Client.DescribeWorkflowExecution(ctx, investigation.WorkflowID(in), "")
		state := "failed"
		var missing *serviceerror.NotFound
		switch {
		case errors.As(err, &missing):
			// Started but unknown to Temporal: its history is gone.
		case err != nil:
			return err
		default:
			switch desc.GetWorkflowExecutionInfo().GetStatus() {
			case enums.WORKFLOW_EXECUTION_STATUS_FAILED, enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
			case enums.WORKFLOW_EXECUTION_STATUS_CANCELED, enums.WORKFLOW_EXECUTION_STATUS_TERMINATED:
				state = "cancelled"
			default:
				continue
			}
		}
		if err := t.Store.End(ctx, in, state); err != nil {
			return err
		}
	}
	return nil
}
