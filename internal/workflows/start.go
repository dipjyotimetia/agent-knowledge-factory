package workflows

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

func ignoreAlreadyStarted(err error) error {
	if _, ok := errors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err); ok {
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

// AttemptQueue is the Temporal task queue of a workspace's attempts: the
// configured name (default knowledge-curator) suffixed with the workspace.
func AttemptQueue(configured, workspace string) string {
	if configured == "" {
		configured = "knowledge-curator"
	}
	return configured + "-" + workspace
}

// StartInvestigation enqueues an attempt for the gap. A gap that can no
// longer be investigated is not an error.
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
// recorded. Its steps are idempotent in the operation ledger. A failure on
// one attempt does not stop the others: the errors are joined.
func (t AttemptStarter) Dispatch(ctx context.Context) error {
	inputs, err := t.Store.Starts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, in := range inputs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := t.dispatchOne(ctx, in); err != nil {
			// One attempt that cannot start must not block the later ones.
			errs = append(errs, fmt.Errorf("dispatch %s: %w", in.AttemptID, err))
		}
	}
	return errors.Join(errs...)
}

func (t AttemptStarter) dispatchOne(ctx context.Context, in investigation.Input) error {
	attempt, err := t.Store.Get(ctx, in)
	if err != nil {
		return err
	}
	_, err = t.Client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: investigation.WorkflowID(in), TaskQueue: t.Queue,
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
	}, InvestigateGapWorkflow, InvestigationRun{Input: in, ReviewOnly: attempt.State == investigation.StateReview || attempt.State == investigation.StateParked})
	if err = ignoreAlreadyStarted(err); err != nil {
		return err
	}
	return t.Store.Started(ctx, in)
}

// ErrReconcileList reports that Reconcile could not list the live attempts,
// so the caller backs off instead of retrying at once.
var ErrReconcileList = errors.New("list live attempts")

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
// attempt dispatched again since it was listed is not touched. Attempts
// pinned to an older policy that can never be dispatched (queued, or running
// but not started for StrandedAfter) are ended by Store.EndStranded.
//
// One call visits one page of live attempts after the cursor and returns the
// cursor for the next call, empty after the last page, so the caller rotates
// through every attempt across calls and one call's deadline never starves
// the later pages. A failure on one attempt does not stop the others: the
// errors are joined.
func (t AttemptStarter) Reconcile(ctx context.Context, after string) (string, error) {
	errs := []error{t.Store.EndStranded(ctx)}
	page, err := t.Store.Live(ctx, after)
	if err != nil {
		return after, errors.Join(append(errs, fmt.Errorf("%w: %w", ErrReconcileList, err))...)
	}
	done := after
	for _, attempt := range page {
		if ctx.Err() != nil {
			// The next call resumes after the last attempt visited.
			return done, errors.Join(append(errs, ctx.Err())...)
		}
		errs = append(errs, t.reconcileOne(ctx, attempt))
		done = attempt.AttemptID
	}
	next := ""
	if len(page) == investigation.LivePageSize {
		next = page[len(page)-1].AttemptID
	}
	return next, errors.Join(errs...)
}

func (t AttemptStarter) reconcileOne(ctx context.Context, attempt investigation.LiveAttempt) error {
	desc, err := t.Client.DescribeWorkflow(ctx, investigation.WorkflowID(attempt.Input), "")
	var missing *serviceerror.NotFound
	switch {
	case errors.As(err, &missing):
		return t.Store.Redispatch(ctx, attempt)
	case err != nil:
		return err
	}
	switch desc.RawResponse.GetWorkflowExecutionInfo().GetStatus() {
	case enums.WORKFLOW_EXECUTION_STATUS_FAILED, enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
		return t.Store.EndDispatch(ctx, attempt, investigation.StateFailed)
	case enums.WORKFLOW_EXECUTION_STATUS_CANCELED, enums.WORKFLOW_EXECUTION_STATUS_TERMINATED:
		return t.Store.EndDispatch(ctx, attempt, investigation.StateCancelled)
	}
	return nil
}
