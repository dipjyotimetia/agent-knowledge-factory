package workflows

import (
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Signals of InvestigateGapWorkflow.
const (
	// SignalResume wakes the review wait for an immediate check.
	SignalResume = "resume-investigation"
	// SignalAttemptReview carries a reviewer's decision; true requests the
	// rejection of the attempt's proposal.
	SignalAttemptReview = "investigation-review"
)

// InvestigationRun is the input of InvestigateGapWorkflow. ReviewOnly skips
// preparation and opening and only watches the pull request.
// RejectRequested carries a pending rejection across continue-as-new.
type InvestigationRun struct {
	Input           investigation.Input
	ReviewOnly      bool
	RejectRequested bool
	// EscalatedAt is the review clock (ReviewState.ReviewAt) this run last
	// escalated for. It survives continue-as-new so a deadline escalates once.
	EscalatedAt time.Time
}

// ReviewState is the result of CheckInvestigationReview: the attempt state
// (see the investigation.State constants), when review started and whether a
// reminder was sent.
type ReviewState struct {
	State    string
	ReviewAt time.Time
	Reminded bool
	// EscalateDue is set by the activity when review.escalate_after is on and
	// the pull request has been in review at least that long.
	EscalateDue bool `json:",omitempty"`
}

func activityOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 3 * time.Minute, HeartbeatTimeout: 35 * time.Second, WaitForCancellation: true,
		RetryPolicy: activityRetry(),
	})
}

func longActivityOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 15 * time.Minute, HeartbeatTimeout: 35 * time.Second, WaitForCancellation: true,
		RetryPolicy: activityRetry(),
	})
}

// activityRetry rides out about a minute and a half of database or forge
// outage (1+2+4+8+16+30+30 seconds of backoff). Its attempt count matches the
// ledger's step cap. Pull request creation is idempotent: a retry finds the
// deterministic branch and its pull request before it writes anything.
func activityRetry() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 30 * time.Second,
		MaximumAttempts: investigation.MaxStepAttempts}
}

// endActivityOptions apply to recording a failed or cancelled attempt. That
// write must outlast an outage: an attempt left running holds a queue slot
// until the worker's reconciliation ends it. A non-retryable error still
// stops it at once.
func endActivityOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute, ScheduleToCloseTimeout: 24 * time.Hour, WaitForCancellation: true,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, BackoffCoefficient: 2, MaximumInterval: 5 * time.Minute},
	})
}

// InvestigateGapWorkflow keeps proposal, evidence and tree bytes in activities.
func InvestigateGapWorkflow(ctx workflow.Context, run InvestigationRun) error {
	ctx = activityOptions(ctx)
	var activities *InvestigationActivities
	defer func() {
		if errors.Is(ctx.Err(), workflow.ErrCanceled) {
			cleanup, cancel := workflow.NewDisconnectedContext(ctx)
			defer cancel()
			cleanup = endActivityOptions(cleanup)
			if err := workflow.ExecuteActivity(cleanup, activities.CancelInvestigation, run.Input).Get(cleanup, nil); err != nil {
				workflow.GetLogger(ctx).Error("attempt cancellation was not persisted", "error", err)
			}
		}
	}()
	if !run.ReviewOnly {
		var actionable bool
		// Preparation runs the curator, whose wall budget (max_wall_time) may
		// be up to 10 minutes, so it gets the long timeout. Heartbeats still
		// catch a dead worker within 35 seconds.
		if err := workflow.ExecuteActivity(longActivityOptions(ctx), activities.PrepareInvestigation, run.Input).Get(ctx, &actionable); err != nil {
			return failInvestigation(ctx, run.Input, err)
		}
		if !actionable {
			return nil
		}
		// Opening runs the full release-gate evaluation of the candidate tree
		// (materialisation, retrieval comparison, optional execution replay)
		// and several forge round trips, so it gets the long timeout too.
		if err := workflow.ExecuteActivity(longActivityOptions(ctx), activities.OpenInvestigation, run.Input).Get(ctx, nil); err != nil {
			return failInvestigation(ctx, run.Input, err)
		}
	}
	failures := 0
	for checks := 0; ctx.Err() == nil; checks++ {
		if checks >= 48 || workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			run.ReviewOnly = true
			signal := workflow.GetSignalChannel(ctx, SignalAttemptReview)
			var reject bool
			for signal.ReceiveAsync(&reject) {
				run.RejectRequested = run.RejectRequested || reject
			}
			return workflow.NewContinueAsNewError(ctx, InvestigateGapWorkflow, run)
		}
		var review ReviewState
		if err := workflow.ExecuteActivity(ctx, activities.CheckInvestigationReview, run.Input, run.RejectRequested).Get(ctx, &review); err == nil {
			failures = 0
			run.RejectRequested = false
			if review.State == investigation.StateCompleted || review.State == investigation.StateCancelled || review.State == investigation.StateFailed {
				return nil
			}
			if review.EscalateDue && !run.EscalatedAt.Equal(review.ReviewAt) {
				if err := workflow.ExecuteActivity(ctx, activities.EscalateInvestigationReview, run.Input, review.ReviewAt).Get(ctx, nil); err == nil {
					run.EscalatedAt = review.ReviewAt
				} else if ctx.Err() != nil {
					return ctx.Err()
				} else {
					// The next hourly check tries again. Escalation never
					// fails or ends the review wait.
					workflow.GetLogger(ctx).Warn("review escalation failed", "error_type", activityErrorType(err))
				}
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			if reviewCheckRefused(err) && workflow.GetVersion(ctx, reviewCheckRefusedChange, workflow.DefaultVersion, 1) == 1 {
				// The attempt's identity or workspace was refused: no later
				// check can pass, so do not hold the slot for a day.
				return failInvestigation(ctx, run.Input, err)
			}
			failures++
			workflow.GetLogger(ctx).Warn("review check failed", "error_type", activityErrorType(err), "consecutive_failures", failures)
			if failures >= 24 {
				return failInvestigation(ctx, run.Input, err)
			}
		}
		waiter, cancel := workflow.WithCancel(ctx)
		timer := workflow.NewTimer(waiter, time.Hour)
		selector := workflow.NewSelector(ctx)
		selector.AddFuture(timer, func(workflow.Future) {})
		selector.AddReceive(workflow.GetSignalChannel(ctx, SignalResume), func(c workflow.ReceiveChannel, _ bool) {
			var wake bool
			c.Receive(ctx, &wake)
		})
		selector.AddReceive(workflow.GetSignalChannel(ctx, SignalAttemptReview), func(c workflow.ReceiveChannel, _ bool) {
			var reject bool
			c.Receive(ctx, &reject)
			run.RejectRequested = run.RejectRequested || reject
		})
		selector.Select(ctx)
		cancel()
	}
	return ctx.Err()
}

// failInvestigation records the end of an attempt whose step failed. Only a
// deterministic verdict on the proposal or the attempt (see deterministic)
// fails the gap. Anything else (a database, forge, source or provider outage
// that outlasted the retries, a timeout, an exhausted step budget, a
// permission or credential problem) ends the attempt with a transient result
// and returns the gap to triaged, so the drain's bounded retry offers it again.
func failInvestigation(ctx workflow.Context, in investigation.Input, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var activities *InvestigationActivities
	end := activities.FailInvestigationTransient
	if deterministic(cause) {
		end = activities.FailInvestigation
	}
	if err := workflow.ExecuteActivity(endActivityOptions(ctx), end, in).Get(ctx, nil); err != nil {
		return err
	}
	return cause
}

// deterministicFailures are the activity error types that would repeat for the
// same attempt: a rejected proposal or pull request, an identity mismatch, a
// refused workspace and a forge refusal of the request itself.
var deterministicFailures = map[string]bool{"validation": true, "identity": true, "workspace_refused": true, "forge-rejected": true}

// deterministic reports whether an activity failure is a verdict rather than
// an infrastructure stop. Timeouts and every other error type are not.
func deterministic(err error) bool {
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) && deterministicFailures[appErr.Type()]
}

// reviewCheckRefusedChange versions the early end of the review wait on a
// refused identity or workspace. Histories recorded before it keep waiting
// out the 24 failed checks on replay.
const reviewCheckRefusedChange = "review-check-refused-fails-at-once"

// reviewCheckRefused reports a review-check failure that no retry can
// change: the attempt's identity or the bound workspace was refused. Other
// deterministic verdicts (validation, a forge 4xx) keep the hourly retry,
// because an operator can still fix their cause during the review wait.
func reviewCheckRefused(err error) bool {
	switch activityErrorType(err) {
	case "identity", "workspace_refused":
		return true
	}
	return false
}

// activityErrorType names an activity failure for logs. The error from an
// activity future is always a *temporal.ActivityError, so %T says nothing;
// the application error type the activity chose does.
func activityErrorType(err error) string {
	var appErr *temporal.ApplicationError
	var timeout *temporal.TimeoutError
	var canceled *temporal.CanceledError
	switch {
	case errors.As(err, &appErr):
		return appErr.Type()
	case errors.As(err, &timeout):
		return "timeout"
	case errors.As(err, &canceled):
		return "canceled"
	}
	return "unknown"
}

// DrainInvestigationsInput is the input of DrainInvestigationsWorkflow:
// the workspace and the gap cursor to continue after.
type DrainInvestigationsInput struct {
	WorkspaceID string
	After       string
}

// DrainInvestigationsWorkflow pages canonical gaps into the same queue as intake.
func DrainInvestigationsWorkflow(ctx workflow.Context, in DrainInvestigationsInput) error {
	ctx = longActivityOptions(ctx)
	var activities *InvestigationActivities
	for range 10 {
		var next string
		if err := workflow.ExecuteActivity(ctx, activities.DrainInvestigationPage, in).Get(ctx, &next); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		in.After = next
		if workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			break
		}
	}
	return workflow.NewContinueAsNewError(ctx, DrainInvestigationsWorkflow, in)
}

// RetainWorkspaceWorkflow has its own idempotent activity and schedule.
func RetainWorkspaceWorkflow(ctx workflow.Context, workspace string) error {
	ctx = longActivityOptions(ctx)
	var activities *InvestigationActivities
	return workflow.ExecuteActivity(ctx, activities.RetainWorkspace, workspace).Get(ctx, nil)
}
