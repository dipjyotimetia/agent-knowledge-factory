package discovery_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/google/uuid"
)

const (
	limitURI   = "kb://banking/rules/transfer-limit"
	styleURI   = "kb://banking/style-guide"
	durableFix = "The daily transfer limit is outdated: it should be 25,000."
)

func correctionRuns(uri, text string, actors ...string) learningtest.Scenario {
	var s learningtest.Scenario
	for i, actor := range actors {
		s.Runs = append(s.Runs, learningtest.Run{ID: "r" + string(rune('1'+i)), Actor: actor, Task: "payment-reconciliation", OffsetMinutes: 10 * (i + 1),
			Outcome: "success", Used: []string{uri}, Corrections: 1, CorrectionText: text})
	}
	return s
}

func (r *rig) withFeedback() *feedback.Store {
	store := &feedback.Store{DB: r.app, Clock: r.discClock.now}
	r.svc.Feedback = feedback.Discovery{Store: *store, Workspace: r.ws}
	return store
}

func (r *rig) reviewer() feedback.Reviewer {
	return feedback.Reviewer{WorkspaceID: r.ws, ActorID: "rev-1", Role: auth.RoleReviewer}
}

// 29-B: only a durable correction counts toward a candidate. A repeated
// personal preference, a task note or an exception does not become a gap.
func Test29BDiscoveryCountsOnlyDurableCorrections(t *testing.T) {
	r := newRig(t)
	store := r.withFeedback()
	r.ingest(t, correctionRuns(limitURI, durableFix, "qe-1", "qe-2"), "d-")
	r.ingest(t, correctionRuns(styleURI, "I prefer short answers and my style is bullet points.", "qe-1", "qe-2"), "p-")
	r.ingest(t, correctionRuns("kb://banking/rules/sandbox", "For this task only, use the sandbox endpoint instead of production.", "qe-3", "qe-4"), "t-")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 1 || views[0].Entity != limitURI || views[0].Status != learning.StatusEligible || views[0].DistinctRunCount != 2 {
		t.Fatalf("candidates = %+v, want only the durable correction", views)
	}
	if res := r.dispatch(t); res.Created != 1 || r.gapCount(t) != 1 {
		t.Fatalf("dispatch = %+v gaps=%d", res, r.gapCount(t))
	}
	// Every correction text was stored as feedback with its own classification.
	recs, err := store.List(context.Background(), r.ws, feedback.Filter{Channel: feedback.ChannelExperience}, experienceCursor(), 100)
	if err != nil || len(recs) != 6 {
		t.Fatalf("feedback rows = %d %v", len(recs), err)
	}
	kinds := map[feedback.Kind]int{}
	for _, rec := range recs {
		kinds[rec.Class.Kind]++
	}
	if kinds[feedback.KindDomainCorrection] != 2 || kinds[feedback.KindUserPreference] != 2 || kinds[feedback.KindTaskContext] != 2 {
		t.Fatalf("kinds = %v", kinds)
	}
	// Replaying the scan changes nothing.
	signals := r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws)
	r.drain(t)
	r.drain(t)
	if again := r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws); again != signals || r.count(t, `SELECT count(*) FROM feedback WHERE workspace_id=$1`, r.ws) != 6 {
		t.Fatal("a repeated scan duplicated signals or feedback")
	}
}

// Without the feedback source the KF-27 behaviour is unchanged: every
// correction counts. This pins the intentional difference.
func Test29BWithoutClassificationEveryCorrectionStillCounts(t *testing.T) {
	r := newRig(t)
	r.ingest(t, correctionRuns(styleURI, "I prefer short answers and my style is bullet points.", "qe-1", "qe-2"), "p-")
	r.drain(t)
	if views := r.list(t, discovery.ListFilter{}); len(views) != 1 || views[0].Status != learning.StatusEligible {
		t.Fatalf("baseline candidates = %+v", views)
	}
}

// 29-E: a reviewer can attest a correction the rules left local. It then reaches
// the same candidate-to-gap mechanism, exactly once, with no second path.
func Test29EAttestedFeedbackFeedsTheSharedMechanism(t *testing.T) {
	r := newRig(t)
	store := r.withFeedback()
	r.ingest(t, correctionRuns(limitURI, "Thanks, the limit remark was interesting.", "qe-1", "qe-2"), "u-")
	r.drain(t)
	if views := r.list(t, discovery.ListFilter{}); len(views) != 0 {
		t.Fatalf("unknown corrections made candidates: %+v", views)
	}
	recs, err := store.List(context.Background(), r.ws, feedback.Filter{Status: feedback.StatusNew}, experienceCursor(), 100)
	if err != nil || len(recs) != 2 {
		t.Fatalf("queued feedback = %d %v", len(recs), err)
	}
	for _, rec := range recs {
		if _, err := store.Decide(context.Background(), r.reviewer(), rec.ID, feedback.Decision{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace,
			Attest: true, ReasonCode: "confirmed"}); err != nil {
			t.Fatal(err)
		}
	}
	res := r.drain(t)
	if res.CandidatesCreated != 1 || res.BecameEligible != 1 {
		t.Fatalf("scan after attestation = %+v", res)
	}
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 1 || views[0].Entity != limitURI || views[0].Scope != learning.FeedbackTask || views[0].Kind != learning.KindHumanCorrection {
		t.Fatalf("candidates = %+v", views)
	}
	if d := r.dispatch(t); d.Created != 1 || r.gapCount(t) != 1 {
		t.Fatalf("dispatch = %+v", d)
	}
	gap := r.text(t, `SELECT knowledge_refs[1] FROM gap_reports WHERE workspace_id=$1`, r.ws)
	if gap != limitURI {
		t.Fatalf("gap ref = %s", gap)
	}
	r.drain(t)
	if n := r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws); n != 2 {
		t.Fatalf("signals = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM detector_checkpoints WHERE workspace_id=$1 AND detector='feedback'`, r.ws); n != 1 {
		t.Fatal("the feedback stream has no checkpoint")
	}
	if n := r.count(t, `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1`, r.ws); n != 1 {
		t.Fatalf("candidates = %d", n)
	}
	// A dismissed or re-scoped feedback is not counted again.
	if d := r.dispatch(t); d.Created != 0 || r.gapCount(t) != 1 {
		t.Fatalf("second dispatch = %+v", d)
	}
}

// 29-D: a human edit of a pull request starts nothing by itself. Classified as
// a durable correction by a reviewer, it reaches the shared mechanism once.
func Test29DReviewEditsOpenNoGapUntilClassified(t *testing.T) {
	r := newRig(t)
	store := r.withFeedback()
	ctx := context.Background()
	var fbIDs []string
	for i := range 2 {
		proposal := uuid.NewString()
		r.exec(t, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update')`, proposal, r.ws, uuid.NewString())
		in := feedback.ReviewInput{WorkspaceID: r.ws, ProposalID: proposal, PRNumber: i + 1, BaseSHA: "abc00001", HeadSHA: "abc00002", MergeSHA: "abc00003",
			Proposed: map[string]string{"a.md": "one\n"}, Head: map[string]string{"a.md": "one\nrule " + string(rune('A'+i)) + "\n"}, Merged: map[string]string{"a.md": "one\nrule " + string(rune('A'+i)) + "\n"},
			Paths: []string{"a.md"}}
		if res, err := store.CaptureReview(ctx, in); err != nil || res.Recorded != 1 {
			t.Fatalf("capture: %+v %v", res, err)
		}
	}
	r.drain(t)
	if views := r.list(t, discovery.ListFilter{}); len(views) != 0 || r.gapCount(t) != 0 {
		t.Fatalf("a human edit opened candidates or gaps: %+v", views)
	}
	recs, err := store.List(ctx, r.ws, feedback.Filter{Channel: feedback.ChannelPRDiff}, experienceCursor(), 100)
	if err != nil || len(recs) != 2 {
		t.Fatalf("review feedback = %d %v", len(recs), err)
	}
	for _, rec := range recs {
		fbIDs = append(fbIDs, rec.ID)
		if _, err := store.Decide(ctx, r.reviewer(), rec.ID, feedback.Decision{Kind: feedback.KindProcedureCorrection, Scope: feedback.ScopeWorkspace, ReasonCode: "durable-rule"}); err != nil {
			t.Fatal(err)
		}
	}
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 1 || views[0].Status != learning.StatusEligible || views[0].Kind != learning.KindHumanCorrection {
		t.Fatalf("after classification: %+v", views)
	}
	if d := r.dispatch(t); d.Created != 1 {
		t.Fatalf("dispatch = %+v", d)
	}
	// Reclassifying again does not count the same feedback twice.
	if _, err := store.Decide(ctx, r.reviewer(), fbIDs[0], feedback.Decision{Kind: feedback.KindProcedureCorrection, Scope: feedback.ScopeWorkspace, ReasonCode: "reconfirmed", Attest: true}); err != nil {
		t.Fatal(err)
	}
	r.drain(t)
	if n := r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws); n != 2 {
		t.Fatalf("signals = %d", n)
	}
	if r.gapCount(t) != 1 {
		t.Fatalf("gaps = %d", r.gapCount(t))
	}
}

func experienceCursor() experience.Cursor { return experience.Cursor{} }
