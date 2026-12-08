package demo_test

import (
	"context"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/jackc/pgx/v5"
)

// openDeterministic prepares and opens the banking dedupe fix without a model.
func openDeterministic(t *testing.T, f *agenticFixture) {
	t.Helper()
	ctx := context.Background()
	f.activities.Steps.Rules = []curator.Rule{curator.BankingDedupeRule()}
	if actionable, err := f.activities.PrepareInvestigation(ctx, f.in); err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if err := f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
}

// A parked attempt still observes its pull request: a later merge finishes
// it exactly as a reviewed one, releases the gap and publishes.
func TestParkedAttemptFinishesWhenItsPullRequestMerges(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	openDeterministic(t, f)
	if err := f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET review_at=now()-interval '31 days' WHERE workspace_id=$1 AND id=$2`, f.ws, f.in.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "parked" {
		t.Fatalf("expiry %+v %v", review, err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "parked" {
		t.Fatalf("open PR while parked %+v %v", review, err)
	}
	if _, err := f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "completed" {
		t.Fatalf("a merge of a parked PR was not observed: %+v %v", review, err)
	}
	if n := f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2 AND state IN ('queued','running','review','parked')`, f.ws, f.gap.ID); n != 0 {
		t.Fatalf("the gap is still locked by %d live attempt(s)", n)
	}
	if _, err := f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := f.gapStore.Status(ctx, f.ws, f.gap.ID)
	if err != nil || (current.State != domain.StatePublished && current.State != domain.StateVerified) {
		t.Fatalf("gap %+v %v", current, err)
	}
}

// armedForge reports auto-merge as armed and records what the curator asks.
type armedForge struct {
	*recordingForge
	mu  sync.Mutex
	got []publish.AutoMergeRequest
}

func (f *armedForge) RequestNonSkillAutoMerge(_ context.Context, req publish.AutoMergeRequest) (publish.AutoMergeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, req)
	if req.Policy.Killed || !req.Policy.Enabled {
		return publish.AutoMergeResult{Action: "disabled", Reason: "kill-switch", Number: req.Number}, nil
	}
	return publish.AutoMergeResult{Action: "enabled", Reason: "gates-passed", Number: req.Number}, nil
}

// Rejecting a review disarms GitHub auto-merge, so the open pull request
// cannot merge and publish later.
func TestRejectedReviewDisarmsAutoMerge(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	forge := &armedForge{recordingForge: f.forge}
	f.activities.Steps.Publisher = forge
	f.activities.Steps.AutoMerge = publish.AutoMergePolicy{Enabled: true}
	openDeterministic(t, f)
	forge.mu.Lock()
	opened := len(forge.got)
	forge.mu.Unlock()
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, true); err != nil || review.State != "completed" {
		t.Fatalf("reject %+v %v", review, err)
	}
	forge.mu.Lock()
	defer forge.mu.Unlock()
	if len(forge.got) <= opened {
		t.Fatal("the rejection did not ask the forge to disarm auto-merge")
	}
	last := forge.got[len(forge.got)-1]
	if !last.Policy.Killed || last.Number != 1 {
		t.Fatalf("disarm request %+v", last)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND object_id=$2 AND action='non-skill-auto-merge-disabled'`, f.ws, f.in.AttemptID); n != 1 {
		t.Fatalf("disarm audit rows = %d", n)
	}
	if gap, err := f.gapStore.Status(ctx, f.ws, f.gap.ID); err != nil || gap.State != domain.StateRejected {
		t.Fatalf("gap %+v %v", gap, err)
	}
}
