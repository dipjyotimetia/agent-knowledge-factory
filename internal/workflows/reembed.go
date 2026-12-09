package workflows

import (
	"context"
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// ReembedInput is one workspace's backfill. The workflow history holds counts
// and the model identity, never section text.
type ReembedInput struct {
	WorkspaceID string
	BatchSize   int
	// Cursor is the last section digest a batch read. Withheld sections stay
	// pending, so the next batch starts after it.
	Cursor string
}

// ReembedProgress is one batch. Done means nothing storable remains for the
// current model version. A version change makes sections pending again.
type ReembedProgress struct {
	Stored    int
	Withheld  int
	Done      bool
	Cursor    string
	Model     string
	Version   string
	Dimension int
}

// ReembedWorkspaceWorkflow embeds served sections in batches until the current
// model version is caught up. Each batch is an activity, so a restart resumes
// at the next batch and the provider is not called from workflow code.
func ReembedWorkspaceWorkflow(ctx workflow.Context, in ReembedInput) error {
	if in.WorkspaceID == "" {
		return temporal.NewNonRetryableApplicationError("workspace is required", "invalid", nil)
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		WaitForCancellation: true,
		RetryPolicy:         activityRetry(),
	})
	var activities *ReembedActivities
	for {
		var progress ReembedProgress
		if err := workflow.ExecuteActivity(ctx, activities.EmbedBatch, in).Get(ctx, &progress); err != nil {
			return err
		}
		if progress.Done {
			return nil
		}
		in.Cursor = progress.Cursor
		if workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
			return workflow.NewContinueAsNewError(ctx, ReembedWorkspaceWorkflow, in)
		}
	}
}

// ReembedActivities embeds one batch of served section text.
type ReembedActivities struct {
	Index *index.Service
	// Engine carries the provider. Embedder nil means there is nothing to do.
	Engine retrieval.Engine
	// BoundWorkspace is the only workspace this process embeds. Empty skips
	// the check, which is how unit tests exercise more than one workspace.
	BoundWorkspace string
	Batch          int
}

// EmbedBatch embeds one page and heartbeats so a slow provider does not look
// like a dead activity. Text stays in the activity. A secret is withheld and
// counted, not sent.
func (a *ReembedActivities) EmbedBatch(ctx context.Context, in ReembedInput) (ReembedProgress, error) {
	ctx, span := otel.Tracer("akf").Start(ctx, "embed-batch")
	defer span.End()
	span.SetAttributes(attribute.String("akf.workspace", a.BoundWorkspace))
	if err := workspace.Allows(a.BoundWorkspace, in.WorkspaceID); err != nil {
		return ReembedProgress{}, temporal.NewNonRetryableApplicationError(err.Error(), "workspace_refused", err)
	}
	var progress ReembedProgress
	err := heartbeatWhile(ctx, func(ctx context.Context) error {
		var err error
		progress, err = a.embedBatch(ctx, in)
		return err
	})
	if err != nil {
		return ReembedProgress{}, reembedError(err)
	}
	span.SetAttributes(attribute.Int("akf.embedded", progress.Stored), attribute.Int("akf.withheld", progress.Withheld))
	return progress, nil
}

func (a *ReembedActivities) embedBatch(ctx context.Context, in ReembedInput) (ReembedProgress, error) {
	spec := index.EmbeddingSpec{}
	if a.Engine.Embedder != nil {
		spec = a.Engine.Embedder.Spec()
	}
	progress := ReembedProgress{Model: spec.Model, Version: spec.Version, Dimension: spec.Dim, Done: true}
	if a.Engine.Embedder == nil || a.Index == nil {
		return progress, nil
	}
	limit := in.BatchSize
	if limit <= 0 {
		limit = a.Batch
	}
	if limit <= 0 {
		limit = 32
	}
	src := retrieval.PublishedSource(a.Index, in.WorkspaceID)
	got, err := a.Engine.EmbedPendingAfter(ctx, src, in.Cursor, limit)
	if err != nil {
		return ReembedProgress{}, err
	}
	progress.Stored = got.Stored
	progress.Withheld = got.Withheld
	// Done when no section is left after the cursor. Withheld ones are
	// counted and skipped, not retried, so they cannot starve the queue.
	progress.Done = got.Last == ""
	progress.Cursor = got.Last
	return progress, nil
}

// reembedError keeps driver, SQL and provider text out of workflow history,
// as safeActivityError does for the investigation activities. A missing
// policy approval or a misconfigured provider does not pass on retry.
func reembedError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	if vec, ok := errors.AsType[*retrieval.VectorError](err); errors.Is(err, retrieval.ErrNotApproved) || (ok && !vec.Transient()) {
		return temporal.NewNonRetryableApplicationError("re-embed is not configured", "embeddings-config", nil)
	}
	return temporal.NewApplicationError("re-embed batch incomplete", "retryable")
}
