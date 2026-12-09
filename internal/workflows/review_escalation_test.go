package workflows

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// runReviewWait runs the review wait until its first continue-as-new, with
// every check reporting the given state, and returns the escalation calls and
// the continued run.
func runReviewWait(t *testing.T, state ReviewState) (int, InvestigationRun) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	activities := &InvestigationActivities{}
	env.OnActivity(activities.CheckInvestigationReview, mock.Anything, mock.Anything, mock.Anything).Return(state, nil)
	calls := 0
	env.OnActivity(activities.EscalateInvestigationReview, mock.Anything, mock.Anything, mock.Anything).
		Return(func(context.Context, investigation.Input, time.Time) error { calls++; return nil })
	env.ExecuteWorkflow(InvestigateGapWorkflow, InvestigationRun{ReviewOnly: true})
	var continued *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &continued) {
		t.Fatalf("expected continue as new: %v", err)
	}
	var next InvestigationRun
	if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &next); err != nil {
		t.Fatal(err)
	}
	return calls, next
}

// A deadline escalates once, however many hourly checks follow it, and the
// continued run carries the escalation so the next history does not repeat it.
func TestReviewSLAEscalatesOncePerDeadline(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	calls, next := runReviewWait(t, ReviewState{State: "review", ReviewAt: at, EscalateDue: true})
	if calls != 1 || !next.EscalatedAt.Equal(at) {
		t.Fatalf("escalations=%d escalated_at=%v", calls, next.EscalatedAt)
	}
}

// With escalation off (the activity never reports a due deadline) the wait is
// unchanged.
func TestReviewSLAOffDoesNotEscalate(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if calls, next := runReviewWait(t, ReviewState{State: "review", ReviewAt: at}); calls != 0 || !next.EscalatedAt.IsZero() {
		t.Fatalf("escalation off: calls=%d", calls)
	}
}

func TestEscalateInvestigationReviewAuditsOnce(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := "escalate-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "test", MaxConcurrent: 1}
	base := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
            tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
            VALUES($1,$2,0,'',0,'base','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, base); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
            VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2,publication_hold=false WHERE id=$1`, ws, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	g, err := gaps.NewService(app).Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "run", TaskKind: "test",
		Category: domain.CategoryMissingProcedure, Summary: "Need a procedure", Observed: "Missing", Expected: "Procedure",
		ClientEventID: "escalate"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enqueue(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	started, err := store.Starts(ctx)
	if err != nil || len(started) != 1 {
		t.Fatalf("start %d %v", len(started), err)
	}
	in := started[0]
	var reviewAt time.Time
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE investigation_attempts SET state='review',review_at=now()-interval '100 hours'
            WHERE workspace_id=$1 AND id=$2 RETURNING review_at`, ws, in.AttemptID).Scan(&reviewAt)
	}); err != nil {
		t.Fatal(err)
	}
	escalations := func() int {
		var n int
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action=$2 AND object_id=$3`,
				ws, auditActionReviewEscalated, in.AttemptID).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	acts := &InvestigationActivities{Store: store, BoundWorkspace: ws}
	// Off: nothing happens.
	if err := acts.EscalateInvestigationReview(ctx, in, reviewAt); err != nil || escalations() != 0 {
		t.Fatalf("off escalated: %v %d", err, escalations())
	}
	acts.Escalation = ReviewEscalation{After: 72 * time.Hour}
	// A stale review clock is not this deadline.
	if err := acts.EscalateInvestigationReview(ctx, in, reviewAt.Add(-time.Hour)); err != nil || escalations() != 0 {
		t.Fatalf("stale clock escalated: %v %d", err, escalations())
	}
	for range 2 {
		if err := acts.EscalateInvestigationReview(ctx, in, reviewAt); err != nil {
			t.Fatal(err)
		}
	}
	if n := escalations(); n != 1 {
		t.Fatalf("escalations %d, want exactly one per deadline", n)
	}
	// A second execution of a new deadline, while the first still holds the
	// claim (a retry after a timeout), does nothing but report busy; once the
	// first completes, a retry finds it done.
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE investigation_attempts SET review_at=now()-interval '90 hours'
            WHERE workspace_id=$1 AND id=$2 RETURNING review_at`, ws, in.AttemptID).Scan(&reviewAt)
	}); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimEscalation(ctx, in, reviewAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	if err := acts.EscalateInvestigationReview(ctx, in, reviewAt); err == nil || escalations() != 1 {
		t.Fatalf("a held escalation ran twice: %v %d", err, escalations())
	}
	if err := store.CompleteEscalation(ctx, claim, nil); err != nil {
		t.Fatal(err)
	}
	if err := acts.EscalateInvestigationReview(ctx, in, reviewAt); err != nil || escalations() != 1 {
		t.Fatalf("a completed escalation ran again: %v %d", err, escalations())
	}
	if _, err := store.ClaimEscalation(ctx, in, reviewAt.UTC().Format(time.RFC3339Nano)); !errors.Is(err, investigation.ErrDone) {
		t.Fatalf("claim after completion: %v", err)
	}
	// A released claim (a forge failure) is claimed again at once by the
	// activity's retry; a release with a superseded token frees nothing.
	held, err := store.ClaimEscalation(ctx, in, "release-check")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseEscalation(ctx, held); err != nil {
		t.Fatal(err)
	}
	retry, err := store.ClaimEscalation(ctx, in, "release-check")
	if err != nil {
		t.Fatalf("claim after release: %v", err)
	}
	if err := store.ReleaseEscalation(ctx, held); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimEscalation(ctx, in, "release-check"); !errors.Is(err, investigation.ErrBusy) {
		t.Fatalf("a stale release freed the claim: %v", err)
	}
	if err := store.CompleteEscalation(ctx, retry, nil); err != nil {
		t.Fatal(err)
	}
	// The check reports the deadline as due, and only while in review.
	if !acts.Escalation.due("review", 73*time.Hour) || acts.Escalation.due("parked", 73*time.Hour) || acts.Escalation.due("review", time.Hour) {
		t.Fatal("due rule")
	}
	// Another workspace's input is refused.
	other := in
	other.WorkspaceID = "other"
	if err := acts.EscalateInvestigationReview(ctx, other, reviewAt); err == nil {
		t.Fatal("cross-workspace escalation accepted")
	}
}
