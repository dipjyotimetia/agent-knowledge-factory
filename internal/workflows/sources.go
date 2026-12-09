package workflows

import (
	"context"
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// SyncSourcesInput starts one sync run for a workspace. Force ignores each
// source's poll interval.
type SyncSourcesInput struct {
	WorkspaceID string
	Force       bool
}

// SourceSummary is the counts and codes of one source's sync. It holds no
// URL, cursor, token or content.
type SourceSummary struct {
	SourceID  string
	Outcome   string
	Code      string
	Pages     int
	Changes   int
	Snapshots int
	Rejected  int
	Requests  int
}

// SyncSourcesResult is the whole run.
type SyncSourcesResult struct {
	Registered int
	Revoked    int
	Sources    []SourceSummary
	Drift      discovery.DriftResult
}

func sourceActivityOptions(ctx workflow.Context) workflow.Context {
	// The activities heartbeat while they run, so a worker that dies mid-sync
	// is noticed within a minute instead of after the full timeout.
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute, HeartbeatTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: 2 * time.Second, BackoffCoefficient: 2, MaximumInterval: time.Minute, MaximumAttempts: 3,
			NonRetryableErrorTypes: []string{"sources-config"},
		},
	})
}

// SyncSourcesWorkflow reconciles the source registry, syncs each configured
// source in turn, then turns the recorded changes into drift candidates. All
// provider I/O, database access and budget reservation happen in activities.
// A source that fails never stops the next one, and each source has its own
// checkpoint, so no source can skip another's data.
func SyncSourcesWorkflow(ctx workflow.Context, in SyncSourcesInput) (SyncSourcesResult, error) {
	ctx = sourceActivityOptions(ctx)
	var a *SourceActivities
	var out SyncSourcesResult
	var reg sources.RegisterResult
	if err := workflow.ExecuteActivity(ctx, a.ReconcileSources, in.WorkspaceID).Get(ctx, &reg); err != nil {
		return out, err
	}
	out.Registered, out.Revoked = reg.Registered, reg.Revoked
	var ids []string
	if err := workflow.ExecuteActivity(ctx, a.ListSources, in.WorkspaceID).Get(ctx, &ids); err != nil {
		return out, err
	}
	for _, id := range ids {
		var res sources.Result
		if err := workflow.ExecuteActivity(ctx, a.SyncSource, in.WorkspaceID, id, in.Force).Get(ctx, &res); err != nil {
			if ctx.Err() != nil && workflow.GetVersion(ctx, syncCancelStopsChange, workflow.DefaultVersion, 1) == 1 {
				// The run was cancelled: the remaining sources did not fail,
				// they were not synced.
				return out, ctx.Err()
			}
			// One failing source never stops the others, so the run still
			// succeeds; the failure is in the result and in the worker log.
			workflow.GetLogger(ctx).Warn("source sync failed", "source", id, "error_type", activityErrorType(err))
			out.Sources = append(out.Sources, SourceSummary{SourceID: id, Outcome: "failed", Code: "activity-failed"})
			continue
		}
		out.Sources = append(out.Sources, SourceSummary{SourceID: id, Outcome: res.Outcome, Code: res.Code, Pages: res.Pages, Changes: res.Changes,
			Snapshots: res.Snapshots, Rejected: res.Rejected, Requests: res.Requests})
	}
	if err := workflow.ExecuteActivity(ctx, a.ScanSourceDrift, in.WorkspaceID).Get(ctx, &out.Drift); err != nil {
		return out, err
	}
	return out, nil
}

// syncCancelStopsChange versions the early end of a cancelled sync run.
// Before it, every source left after the cancellation was recorded as failed.
const syncCancelStopsChange = "sync-cancel-stops"

// SourceActivities run the source steps. Drift is optional: without learning
// discovery the changes are still recorded, and no candidate is made.
type SourceActivities struct {
	Syncer *sources.Syncer
	Drift  *discovery.Service
}

func (a *SourceActivities) check(workspace string) error {
	if a == nil || a.Syncer == nil || a.Syncer.Workspace == "" || workspace != a.Syncer.Workspace {
		return temporal.NewNonRetryableApplicationError("source sync workspace rejected", "sources-config", nil)
	}
	return nil
}

// ReconcileSources makes the registry match the configuration.
func (a *SourceActivities) ReconcileSources(ctx context.Context, workspace string) (sources.RegisterResult, error) {
	if err := a.check(workspace); err != nil {
		return sources.RegisterResult{}, err
	}
	var res sources.RegisterResult
	err := heartbeatWhile(ctx, func(ctx context.Context) error {
		var err error
		res, err = a.Syncer.Reconcile(ctx, a.Syncer.Sources)
		return err
	})
	res.Rejected = nil
	return res, sourceError(err)
}

// ListSources returns the configured source ids.
func (a *SourceActivities) ListSources(_ context.Context, workspace string) ([]string, error) {
	if err := a.check(workspace); err != nil {
		return nil, err
	}
	return a.Syncer.SourceIDs(), nil
}

// SyncSource runs one bounded sync of one source.
func (a *SourceActivities) SyncSource(ctx context.Context, workspace, sourceID string, force bool) (sources.Result, error) {
	if err := a.check(workspace); err != nil {
		return sources.Result{}, err
	}
	if !force {
		due, err := a.Syncer.Due(ctx, sourceID)
		if err != nil {
			return sources.Result{}, sourceError(err)
		}
		if !due {
			return sources.Result{SourceID: sourceID, Outcome: "skipped", Code: "not-due"}, nil
		}
	}
	var res sources.Result
	err := heartbeatWhile(ctx, func(ctx context.Context) error {
		var err error
		res, err = a.Syncer.SyncSource(ctx, sourceID, "schedule")
		return err
	})
	return res, sourceError(err)
}

// ScanSourceDrift turns recorded changes into drift candidates.
func (a *SourceActivities) ScanSourceDrift(ctx context.Context, workspace string) (discovery.DriftResult, error) {
	if err := a.check(workspace); err != nil {
		return discovery.DriftResult{}, err
	}
	if a.Drift == nil || !a.Drift.Enabled() {
		return discovery.DriftResult{}, nil
	}
	var total discovery.DriftResult
	for range 5 {
		var res discovery.DriftResult
		err := heartbeatWhile(ctx, func(ctx context.Context) error {
			var err error
			res, err = a.Drift.ScanDrift(ctx)
			return err
		})
		if err != nil {
			return total, sourceError(err)
		}
		total.ChangesRead += res.ChangesRead
		total.CandidatesCreated += res.CandidatesCreated
		total.BecameEligible += res.BecameEligible
		total.CandidatesTouched += res.CandidatesTouched
		total.Skipped += res.Skipped
		total.Unlinked += res.Unlinked
		total.More = res.More
		if !res.More {
			break
		}
	}
	return total, nil
}

// sourceError hides driver text, URLs and provider messages from workflow
// history.
func sourceError(err error) error {
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, sources.ErrUnknownSource), errors.Is(err, discovery.ErrDisabled), errors.Is(err, discovery.ErrNotConfigured):
		return temporal.NewNonRetryableApplicationError("source sync is not configured", "sources-config", nil)
	}
	return temporal.NewApplicationError("source sync step incomplete", "retryable")
}

// SourcesScheduleID is the stable schedule and workflow ID of a workspace.
func SourcesScheduleID(workspace string) string { return "akf-sources-" + workspace }

// SourcesSchedule runs the sync workflow every interval. Overlapping runs are
// skipped.
func SourcesSchedule(workspace, queue string, every time.Duration) client.ScheduleOptions {
	id := SourcesScheduleID(workspace)
	return client.ScheduleOptions{
		ID: id, Overlap: enums.SCHEDULE_OVERLAP_POLICY_SKIP,
		Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: every}}},
		Action: &client.ScheduleWorkflowAction{
			ID: id, Workflow: SyncSourcesWorkflow, TaskQueue: queue, Args: []any{SyncSourcesInput{WorkspaceID: workspace}},
		},
	}
}
