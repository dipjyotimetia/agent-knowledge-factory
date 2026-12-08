package demo_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/temporal"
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

// downForge fails every pull request read, as a forge outage would.
type downForge struct{ publish.Forge }

func (downForge) PullRequest(context.Context, int) (publish.PullRequest, error) {
	return publish.PullRequest{}, &publish.HTTPError{Method: "GET", Status: 502}
}

// parkNow moves the attempt's review clock past the parking threshold.
func parkNow(t *testing.T, f *agenticFixture) {
	t.Helper()
	if err := f.app.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET review_at=now()-interval '31 days' WHERE workspace_id=$1 AND id=$2`, f.ws, f.in.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A routine check of a parked attempt during a forge outage is not a
// failure: it stays parked, no error is returned, and nothing is ended.
func TestParkedCheckSurvivesAForgeOutage(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	openDeterministic(t, f)
	parkNow(t, f)
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "parked" {
		t.Fatalf("park %+v %v", review, err)
	}
	f.release.Forge = downForge{f.forge}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "parked" {
		t.Fatalf("parked check during an outage %+v %v", review, err)
	}
	if n := f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND id=$2 AND state='parked' AND result='review-expired'`, f.ws, f.in.AttemptID); n != 1 {
		t.Fatal("the parked attempt was changed by a forge outage")
	}
	// An explicit rejection still needs the forge, so it fails and is retried.
	if _, err := f.activities.CheckInvestigationReview(ctx, f.in, true); err == nil {
		t.Fatal("a rejection completed without reading the pull request")
	}
}

// A parked pull request is never newly armed for auto-merge, even with the
// opt-in on. The kill switch still disarms it.
func TestParkedPullRequestIsNotArmed(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	forge := &armedForge{recordingForge: f.forge}
	f.activities.Steps.Publisher = forge
	openDeterministic(t, f)
	parkNow(t, f)
	f.activities.Steps.AutoMerge = publish.AutoMergePolicy{Enabled: true}
	for range 2 {
		if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "parked" {
			t.Fatalf("parked check %+v %v", review, err)
		}
	}
	forge.mu.Lock()
	for _, req := range forge.got {
		if req.Policy.Enabled && !req.Policy.Killed {
			t.Errorf("a parked pull request was offered for auto-merge: %+v", req)
		}
	}
	forge.got = nil
	forge.mu.Unlock()
	f.activities.Steps.AutoMerge.Killed = true
	if _, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil {
		t.Fatal(err)
	}
	forge.mu.Lock()
	defer forge.mu.Unlock()
	if len(forge.got) == 0 || !forge.got[len(forge.got)-1].Policy.Killed {
		t.Fatalf("the kill switch did not reach a parked pull request: %+v", forge.got)
	}
}

// A configuration change does not strand an attempt already in review: it
// can be found for a reject signal, resumed, and a merge of its pull request
// completes it under its pinned policy.
func TestReviewUnderAnOlderPolicyCompletes(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	openDeterministic(t, f)
	newer := f.store
	newer.PolicyVersion = "changed"
	f.activities.Store = newer
	found, err := newer.Review(ctx, f.gap.ID)
	if err != nil || found != f.in {
		t.Fatalf("review lookup %+v %v", found, err)
	}
	if resumed, err := newer.Resume(ctx, f.in.AttemptID); err != nil || resumed != f.in {
		t.Fatalf("resume %+v %v", resumed, err)
	}
	if _, err := f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "completed" {
		t.Fatalf("merge under an older policy %+v %v", review, err)
	}
}

// landRelease commits an unrelated change to the default branch and publishes
// it, so the attempt's pinned base is no longer the published one.
func landRelease(t *testing.T, f *agenticFixture) {
	t.Helper()
	ctx := context.Background()
	files := f.forge.Files()
	files["log.md"] += "\nA later release.\n"
	f.forge.HumanCommit(files)
	if _, err := f.release.RequestRelease(ctx, publication.Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	for {
		done, err := f.release.Process(ctx)
		if !done {
			break
		}
		if err != nil && !errors.Is(err, publication.ErrRejected) {
			t.Fatal(err)
		}
	}
	base, err := f.release.Baseline(ctx)
	if err != nil || base.SHA == f.baseSHA {
		t.Fatalf("no release landed: %+v %v", base, err)
	}
}

// An operator retry of a pending pull request after a later release adopts
// the pull request already on the attempt's branch. It must not treat the
// moved base as proof that no pull request exists.
func TestRetryPendingPRAfterABaseAdvanceAdoptsTheOpenPullRequest(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	openDeterministic(t, f)
	// The create response was lost: the reservation is pending and the
	// attempt ended pending-pr-failed although PR #1 exists.
	if err := f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='pending' WHERE workspace_id=$1 AND attempt_id=$2 AND kind='pr'`, f.ws, f.in.AttemptID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='failed' WHERE workspace_id=$1 AND attempt_id=$2 AND kind='open'`, f.ws, f.in.AttemptID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='failed',result='pending-pr-failed' WHERE workspace_id=$1 AND id=$2`, f.ws, f.in.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	landRelease(t, f)
	retried, err := f.store.RetryPendingPR(ctx, f.gap.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Ending the retried attempt before the open step ran keeps the guard.
	if n := f.count(`SELECT count(*) FROM operation_ledger WHERE workspace_id=$1 AND attempt_id=$2 AND kind='pr'`, f.ws, retried.AttemptID); n != 1 {
		t.Fatalf("pr rows = %d", n)
	}
	if err := f.activities.OpenInvestigation(ctx, retried); err != nil {
		t.Fatalf("open after retry: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND id=$2 AND state='review'`, f.ws, retried.AttemptID); n != 1 {
		t.Fatal("the retried attempt did not adopt its pull request")
	}
	if n := f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2`, f.ws, f.gap.ID); n != 1 {
		t.Fatalf("a second attempt was queued while PR #1 is open (%d attempts)", n)
	}
	if _, err := f.forge.PullRequest(ctx, 2); err == nil {
		t.Fatal("a second pull request was opened")
	}
	if gap, err := f.gapStore.Status(ctx, f.ws, f.gap.ID); err != nil || gap.State == domain.StateFailed {
		t.Fatalf("gap %+v %v", gap, err)
	}
}

// A retried reservation still counts as a possible pull request: ending the
// attempt before its open step ran keeps the gap blocked, not failed.
func TestEndingARetriedAttemptKeepsThePendingPRGuard(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	openDeterministic(t, f)
	if err := f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='failed' WHERE workspace_id=$1 AND attempt_id=$2 AND kind='open'`, f.ws, f.in.AttemptID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='failed',result='pending-pr-failed' WHERE workspace_id=$1 AND id=$2`, f.ws, f.in.AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	retried, err := f.store.RetryPendingPR(ctx, f.gap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.End(ctx, retried, "failed"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND id=$2 AND result='pending-pr-failed'`, f.ws, retried.AttemptID); n != 1 {
		t.Fatal("ending a retried attempt dropped the pending pull request guard")
	}
	if gap, err := f.gapStore.Status(ctx, f.ws, f.gap.ID); err != nil || gap.State == domain.StateFailed {
		t.Fatalf("gap %+v %v", gap, err)
	}
}

// armedForge reports auto-merge as armed and records what the curator asks.
type armedForge struct {
	*recordingForge
	mu       sync.Mutex
	got      []publish.AutoMergeRequest
	downKill bool // the disarm request fails as a forge outage would
}

func (f *armedForge) RequestNonSkillAutoMerge(_ context.Context, req publish.AutoMergeRequest) (publish.AutoMergeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, req)
	if f.downKill && req.Policy.Killed {
		return publish.AutoMergeResult{}, &publish.HTTPError{Method: "POST", Status: 502}
	}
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

// A disarm that fails does not complete the rejection: the check fails as
// retryable with an audit row, the attempt stays in review, and the next
// check disarms and completes.
func TestFailedDisarmKeepsTheRejectionPending(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	ctx := context.Background()
	forge := &armedForge{recordingForge: f.forge, downKill: true}
	f.activities.Steps.Publisher = forge
	f.activities.Steps.AutoMerge = publish.AutoMergePolicy{Enabled: true}
	openDeterministic(t, f)
	var app *temporal.ApplicationError
	if _, err := f.activities.CheckInvestigationReview(ctx, f.in, true); !errors.As(err, &app) || app.NonRetryable() {
		t.Fatalf("a failed disarm completed the rejection or failed for good: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND id=$2 AND state='review'`, f.ws, f.in.AttemptID); n != 1 {
		t.Fatal("the attempt left review while its pull request is still armed")
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND object_id=$2 AND action='non-skill-auto-merge-refused'`, f.ws, f.in.AttemptID); n != 1 {
		t.Fatalf("disarm-failed audit rows = %d", n)
	}
	forge.mu.Lock()
	forge.downKill = false
	forge.mu.Unlock()
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, true); err != nil || review.State != "completed" {
		t.Fatalf("retry %+v %v", review, err)
	}
}
