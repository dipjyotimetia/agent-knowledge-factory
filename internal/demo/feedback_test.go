package demo_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
)

const movementURI = "kb://banking/events/movement-lifecycle"

func (f *agenticFixture) submitFeedback(actor, uri, text string) feedback.Ack {
	f.t.Helper()
	ack, err := (feedback.Store{DB: f.app}).Submit(context.Background(), feedback.Submission{WorkspaceID: f.ws,
		Principal: auth.Principal{WorkspaceID: f.ws, Role: auth.RoleAgent, ActorID: actor}, Channel: feedback.ChannelMCP,
		KnowledgeURI: uri, Revision: f.baseSHA, Observation: text})
	if err != nil {
		f.t.Fatal(err)
	}
	return ack
}

// 29-A, 29-D, 29-E: the production attempt path offers only the feedback that
// names its knowledge, links it with the proposal, derives source-backed only
// through the evidence validators, captures the human edit of the merged pull
// request once and marks the cited feedback merged. Nothing is consumed.
func Test29AAgenticAttemptLinksItsFeedbackAndCapturesTheHumanEdit(t *testing.T) {
	model := &scriptedModel{}
	f := newAgenticFixture(t, model, curator.Budget{}, nil)
	store := feedback.Store{DB: f.app}
	f.activities.Steps.Feedback = &store
	ctx := context.Background()
	target := f.submitFeedback("qe-1", movementURI, "The deduplication key in the guide is outdated: it should be eventId.")
	pref := f.submitFeedback("qe-1", movementURI, "I prefer shorter answers PREFERENCE-CANARY.")
	other := f.submitFeedback("qe-2", "kb://banking/other/topic", "The refund procedure is outdated: the approval step must come first. UNRELATED-CANARY.")
	draft := f.proposeDraft()
	draft["feedback_ids"] = []string{target.ID}
	model.replies = []string{
		agenticReply("read_feedback", map[string]any{"id": target.ID}),
		agenticReply("read_evidence", map[string]any{"id": readmeID}),
		agenticReply("propose_patch", draft),
	}
	if actionable, err := f.activities.PrepareInvestigation(ctx, f.in); err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if got := f.count(`SELECT count(*) FROM attempt_feedback WHERE workspace_id=$1 AND attempt_id=$2`, f.ws, f.in.AttemptID); got != 1 {
		t.Fatalf("attempt feedback = %d, want only the feedback naming the gap's knowledge", got)
	}
	if got := f.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1 AND proposal_id=$2 AND feedback_id=$3 AND disposition='cited' AND attempt_id=$2`,
		f.ws, f.in.AttemptID, target.ID); got != 1 {
		t.Fatal("the proposal is not linked to the feedback it cited")
	}
	if got := f.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1`, f.ws); got != 1 {
		t.Fatalf("links = %d", got)
	}
	rec, err := store.Get(ctx, f.ws, target.ID)
	if err != nil || rec.Class.Authority != feedback.AuthoritySourceBacked || rec.Class.EvidenceDigest == "" || rec.Class.Status != feedback.StatusLinked {
		t.Fatalf("after the grounded proposal: %+v %v", rec.Class, err)
	}
	// Source-backed first appears in a row the evidence validator wrote, and no
	// request, reviewer or model row ever carries it.
	if got := f.count(`SELECT count(*) FROM feedback_classifications WHERE workspace_id=$1 AND feedback_id=$2 AND authority='source-backed' AND classifier='evidence-validator'`, f.ws, target.ID); got != 1 {
		t.Fatalf("validator rows = %d", got)
	}
	if got := f.count(`SELECT count(*) FROM feedback_classifications WHERE workspace_id=$1 AND authority='source-backed' AND classifier IN ('deterministic','model','reviewer','operator')`, f.ws); got != 0 {
		t.Fatalf("%d source-backed rows came from a non-validator", got)
	}
	for _, id := range []string{pref.ID, other.ID} {
		r, err := store.Get(ctx, f.ws, id)
		if err != nil || len(r.Links) != 0 || r.Class.Authority != feedback.AuthorityUnverified {
			t.Fatalf("unrelated feedback was touched: %+v %v", r, err)
		}
	}
	if got := f.count(`SELECT count(*) FROM feedback_current WHERE workspace_id=$1 AND feedback_id=$2 AND status='classified'`, f.ws, other.ID); got != 1 {
		t.Fatal("unrelated feedback is no longer available")
	}
	for _, canary := range []string{"PREFERENCE-CANARY", "UNRELATED-CANARY"} {
		if strings.Contains(model.allPrompts(), canary) {
			t.Fatalf("%s reached the model", canary)
		}
	}
	if got := f.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1 AND consumed_at IS NOT NULL`, f.ws); got != 0 {
		t.Fatalf("%d feedback rows were consumed", got)
	}
	if err := f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	// A reviewer edits the pull request. A human merges it.
	branch, err := f.forge.BranchFiles(ctx, "curator/"+f.in.AttemptID)
	if err != nil {
		t.Fatal(err)
	}
	const path = "events/movement-lifecycle.md"
	if err := f.forge.Revise(1, path, branch[path]+"\nHUMAN_REVIEW_LINE\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	review, err := f.activities.CheckInvestigationReview(ctx, f.in, false)
	if err != nil || review.State != "completed" {
		t.Fatalf("review %+v %v", review, err)
	}
	if got := f.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1 AND proposal_id=$2 AND path=$3 AND stage='review-edit' AND change_kind='addition' AND attribution='unknown'`,
		f.ws, f.in.AttemptID, path); got != 1 {
		t.Fatalf("captured review edits = %d", got)
	}
	if got := f.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1`, f.ws); got != 1 {
		t.Fatalf("captured changes = %d, want only the human line", got)
	}
	if got := f.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1 AND feedback_id=$2 AND disposition='merged'`, f.ws, target.ID); got != 1 {
		t.Fatal("the cited feedback was not marked merged")
	}
	if got := f.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, f.ws); got != 1 {
		t.Fatalf("a human edit opened a gap: %d gaps", got)
	}
	if strings.Contains(f.jsonOf("audit_events"), "HUMAN_REVIEW_LINE") {
		t.Fatal("the human edit text reached the audit chain")
	}
}

// 29-E: a pull request closed without a merge releases the feedback. It is not
// consumed and stays available for a controlled new attempt.
func Test29EClosedPullRequestReleasesItsFeedback(t *testing.T) {
	model := &scriptedModel{}
	f := newAgenticFixture(t, model, curator.Budget{}, nil)
	store := feedback.Store{DB: f.app}
	f.activities.Steps.Feedback = &store
	ctx := context.Background()
	target := f.submitFeedback("qe-1", movementURI, "The deduplication key in the guide is outdated: it should be eventId.")
	draft := f.proposeDraft()
	draft["feedback_ids"] = []string{target.ID}
	model.replies = []string{agenticReply("read_evidence", map[string]any{"id": readmeID}), agenticReply("propose_patch", draft)}
	if actionable, err := f.activities.PrepareInvestigation(ctx, f.in); err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if err := f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, true); err != nil || review.State != "completed" {
		t.Fatalf("review %+v %v", review, err)
	}
	if gap, err := f.gapStore.Status(ctx, f.ws, f.gap.ID); err != nil || gap.State != domain.StateRejected {
		t.Fatalf("gap = %+v %v", gap, err)
	}
	rec, err := store.Get(ctx, f.ws, target.ID)
	if err != nil || rec.Class.Status != feedback.StatusClassified || len(rec.Links) != 1 || rec.Links[0].Disposition != feedback.DispositionRejected {
		t.Fatalf("after rejection: %+v %v", rec, err)
	}
	if got := f.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1 AND consumed_at IS NOT NULL`, f.ws); got != 0 {
		t.Fatal("a rejection consumed feedback")
	}
	if got := f.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1`, f.ws); got != 0 {
		t.Fatal("a closed pull request captured human edits")
	}
}
