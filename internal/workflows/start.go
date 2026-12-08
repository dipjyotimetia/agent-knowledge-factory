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
// attempt ID at a time: a start while that workflow runs is rejected as
// already started, and the attempt is marked started. Only a live attempt
// that is not marked started is dispatched, so a closed workflow ID is
// reused only for an attempt that still needs a workflow: an operator retry
// of a pending pull request (Store.RetryPendingPR), an attempt whose
// workflow Temporal no longer knows (Reconcile), or one whose start was not
// recorded. Its steps are idempotent in the operation ledger.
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
			WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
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
//
// An attempt whose workflow Temporal does not know (a wiped development
// server, a worker pointed at another namespace) is not ended: its dispatch
// is cleared and Dispatch starts it again. An attempt whose workflow is
// still running, or whose state cannot be read, is left alone, and an
// attempt dispatched again since it was listed is not touched. A running
// attempt pinned to an older policy that is not dispatched is ended, since
// Dispatch starts running attempts only under the current policy.
//
// Every live attempt is visited, a page at a time, and a failure on one does
// not stop the others: the errors are joined.
func (t AttemptStarter) Reconcile(ctx context.Context) error {
	var errs []error
	stranded, err := t.Store.Stranded(ctx)
	errs = append(errs, err)
	for _, in := range stranded {
		errs = append(errs, t.Store.End(ctx, in, "failed"))
	}
	for after := ""; ; {
		page, err := t.Store.Live(ctx, after)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, attempt := range page {
			errs = append(errs, t.reconcileOne(ctx, attempt))
		}
		if len(page) < investigation.LivePageSize {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].AttemptID
	}
}

func (t AttemptStarter) reconcileOne(ctx context.Context, attempt investigation.LiveAttempt) error {
	desc, err := t.Client.DescribeWorkflowExecution(ctx, investigation.WorkflowID(attempt.Input), "")
	var missing *serviceerror.NotFound
	switch {
	case errors.As(err, &missing):
		return t.Store.Redispatch(ctx, attempt)
	case err != nil:
		return err
	}
	switch desc.GetWorkflowExecutionInfo().GetStatus() {
	case enums.WORKFLOW_EXECUTION_STATUS_FAILED, enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
		return t.Store.EndDispatch(ctx, attempt, "failed")
	case enums.WORKFLOW_EXECUTION_STATUS_CANCELED, enums.WORKFLOW_EXECUTION_STATUS_TERMINATED:
		return t.Store.EndDispatch(ctx, attempt, "cancelled")
	}
	return nil
}
