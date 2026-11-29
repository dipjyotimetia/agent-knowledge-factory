package discovery_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Test27EScanCandidateCapBoundsOneScanWithoutLosingWork: a scan never touches
// more candidates than the configured bound, the checkpoint stops before the
// first unevaluated run, and later scans finish the job.
func Test27EScanCandidateCapBoundsOneScanWithoutLosingWork(t *testing.T) {
	r := newRig(t, func(s *discovery.Settings) { s.MaxCandidates = 2 })
	var s learningtest.Scenario
	for i := 1; i <= 5; i++ {
		s.Runs = append(s.Runs, learningtest.Run{ID: fmt.Sprintf("r%d", i), Actor: "qe-1", Task: fmt.Sprintf("task-%d", i),
			Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: i})
	}
	r.ingest(t, s, "")
	first, err := r.svc.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !first.More || first.CandidatesTouched > 2 {
		t.Fatalf("first scan = %+v", first)
	}
	if n := len(r.list(t, discovery.ListFilter{})); n > 2 {
		t.Fatalf("candidates after one scan = %d", n)
	}
	r.drain(t)
	if n := len(r.list(t, discovery.ListFilter{})); n != 5 {
		t.Fatalf("candidates after draining = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws); n != 5 {
		t.Fatalf("signals = %d", n)
	}
}

// Test27FWorkspaceIsolation: candidates, signals, links and gaps never cross a
// workspace, and another workspace's candidate is indistinguishable from a
// missing one.
func Test27FWorkspaceIsolation(t *testing.T) {
	a := newRig(t)
	b := newRig(t)
	s := learningtest.Named("three-stale-refs")
	a.ingest(t, s, "")
	a.drain(t)
	a.dispatch(t)
	// B has the same run IDs and no events of its own.
	if res, err := b.svc.Scan(context.Background()); err != nil || res.EventsRead != 0 || res.CandidatesCreated != 0 {
		t.Fatalf("scan of an empty workspace = %+v err=%v", res, err)
	}
	if len(b.list(t, discovery.ListFilter{})) != 0 {
		t.Fatal("candidates leaked into another workspace")
	}
	av := a.list(t, discovery.ListFilter{})[0]
	if _, err := b.svc.Get(context.Background(), av.ID); !errors.Is(err, discovery.ErrNotFound) {
		t.Fatalf("cross-workspace get = %v", err)
	}
	if err := b.svc.Dismiss(context.Background(), av.ID, "ops-lead", "known-issue", ""); err == nil {
		t.Fatal("cross-workspace dismissal succeeded")
	}
	// Row-level security, as the runtime role: B's session sees none of A's rows
	// and cannot write a row for A.
	for _, table := range []string{"learning_candidates", "candidate_signals", "candidate_gap_links", "detector_checkpoints"} {
		var n int
		err := b.app.WithWorkspace(context.Background(), b.ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE workspace_id=$1`, a.ws).Scan(&n)
		})
		if err != nil || n != 0 {
			t.Fatalf("%s: other workspace rows visible: n=%d err=%v", table, n, err)
		}
	}
	err := b.app.WithWorkspace(context.Background(), b.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO detector_checkpoints(workspace_id,detector,detector_version) VALUES($1,'x',1)`, a.ws)
		return err
	})
	if err == nil {
		t.Fatal("a session wrote a checkpoint for another workspace")
	}
	// Identical events in B produce B's own candidate and gap.
	b.ingest(t, s, "")
	b.drain(t)
	b.dispatch(t)
	if len(b.list(t, discovery.ListFilter{})) != 1 || b.gapCount(t) != 1 || a.gapCount(t) != 1 {
		t.Fatalf("each workspace must hold exactly its own: b=%d gaps b=%d a=%d", len(b.list(t, discovery.ListFilter{})), b.gapCount(t), a.gapCount(t))
	}
}

// Test27FNoSecretOrCorrectionTextLeaks: correction text, even with a canary and
// a customer email, never reaches a candidate, signal, link, checkpoint, gap,
// gap event or audit record.
func Test27FNoSecretOrCorrectionTextLeaks(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("two-corrections"), "")
	if n := r.count(t, `SELECT count(*) FROM experience_events WHERE workspace_id=$1 AND correction_text LIKE '%CANARY-correction-9f3a%'`, r.ws); n == 0 {
		t.Fatal("fixture did not store the correction text, so the test proves nothing")
	}
	r.drain(t)
	r.dispatch(t)
	if r.gapCount(t) != 1 {
		t.Fatalf("gaps = %d", r.gapCount(t))
	}
	for _, table := range []string{"learning_candidates", "candidate_signals", "candidate_gap_links", "detector_checkpoints", "gap_reports", "gap_events", "audit_events"} {
		dump := r.text(t, `SELECT coalesce(string_agg(row_to_json(t)::text, ' '), '') FROM `+table+` t WHERE workspace_id=$1`, r.ws)
		if dump == "" {
			t.Fatalf("%s is empty", table)
		}
		for _, leak := range []string{"CANARY", "jane.doe", "example.com", "redacted-email"} {
			if strings.Contains(dump, leak) {
				t.Fatalf("%s contains %q", table, leak)
			}
		}
	}
	view := r.list(t, discovery.ListFilter{})[0]
	gap := gapDomain(t, r, view.GapID)
	for _, text := range []string{gap.Report.Summary, gap.Report.Observed, gap.Report.Expected, gap.Report.TaskKind} {
		if strings.ContainsAny(text, "@") || strings.Contains(strings.ToLower(text), "canary") {
			t.Fatalf("gap text leaks: %q", text)
		}
	}
	// The gap names no run, no actor and no event.
	for _, id := range []string{"r1", "r2", "qe-1", "qe-2"} {
		if strings.Contains(gap.Report.Observed+gap.Report.Summary, id) {
			t.Fatalf("gap names %s", id)
		}
	}
}

// Test27FAgentCannotActAsTheDetector: a client credential cannot take the
// detector identity, its own gap with the same client event ID does not collide
// with the detector's, and the detector's gap is an ordinary new gap that
// enters the canonical investigation queue.
func Test27FAgentCannotActAsTheDetector(t *testing.T) {
	if domain.ValidClientActorID("detector") || domain.ValidClientActorID("Detector") {
		t.Fatal("detector is a valid client actor")
	}
	if domain.ValidOperatorID("detector") {
		t.Fatal("detector is a valid operator")
	}
	if _, err := auth.New([]config.Token{{Token: "t", WorkspaceID: "banking-demo", Role: auth.RoleAgent, ActorID: "detector"}}); err == nil {
		t.Fatal("a token took the detector identity")
	}
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	r.drain(t)
	view := r.list(t, discovery.ListFilter{})[0]
	// The agent guesses the idempotency key and files its own gap first.
	forged := discovery.BuildReport(r.ws, learning.Candidate{ID: view.ID, Scope: "payment-reconciliation", FailureClass: learning.ReasonStaleRef, Entity: entityA,
		ObservedRelease: learningtest.Revision, Severity: learning.SeverityLow}, r.svc.Settings)
	forged.Summary, forged.Observed = "forged by an agent", "forged by an agent"
	agentGap, err := r.gaps.ReportAs(context.Background(), forged, "http", r.principal("qe-1"))
	if err != nil {
		t.Fatal(err)
	}
	r.dispatch(t)
	view = r.list(t, discovery.ListFilter{})[0]
	if view.GapID == "" || view.GapID == agentGap.ID {
		t.Fatalf("the detector adopted the agent's gap: %+v", view)
	}
	agents := r.text(t, `SELECT string_agg(agent_id, ',' ORDER BY agent_id) FROM gap_reports WHERE workspace_id=$1 AND client_event_id=$2`, r.ws, "candidate:"+view.ID)
	if agents != "actor:detector,actor:qe-1" {
		t.Fatalf("agents = %s", agents)
	}
	// The detector's gap enters the same queue as an agent-reported gap.
	store := investigation.Store{DB: r.app, Workspace: r.ws, PolicyVersion: "v1", MaxConcurrent: 1}
	starter := workflows.AttemptStarter{Store: store}
	real := r.newService()
	real.Starter = starter
	// Reset the link to created so the real starter runs once.
	r.exec(t, `UPDATE candidate_gap_links SET state='created', started_at=NULL WHERE workspace_id=$1`, r.ws)
	if _, err := real.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2 AND state='queued'`, r.ws, view.GapID); n != 1 {
		t.Fatalf("queued attempts for the detector gap = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM proposals WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("proposals = %d", n)
	}
}

// Test27FRepeatedSignalsFromOneActorNeedMoreActors: a workspace that requires
// two actors is not moved by one actor generating the threshold alone.
func Test27FRepeatedSignalsFromOneActorNeedMoreActors(t *testing.T) {
	r := newRig(t, func(s *discovery.Settings) { s.MinActors = 2 })
	var s learningtest.Scenario
	for i := 1; i <= 4; i++ {
		s.Runs = append(s.Runs, learningtest.Run{ID: fmt.Sprintf("r%d", i), Actor: "one-actor", Task: "payment-reconciliation",
			Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: i})
	}
	r.ingest(t, s, "")
	r.drain(t)
	v := r.list(t, discovery.ListFilter{})[0]
	if v.Status != learning.StatusObserved || v.DistinctRunCount != 4 || v.DistinctActors != 1 {
		t.Fatalf("candidate = %+v", v)
	}
	found := false
	for _, code := range v.ReasonCodes {
		found = found || code == string(learning.ReasonFewActors)
	}
	if !found {
		t.Fatalf("reasons = %v", v.ReasonCodes)
	}
	if r.dispatch(t); r.gapCount(t) != 0 {
		t.Fatal("one actor created a gap")
	}
	r.ingestRun(t, learningtest.Run{ID: "r9", Actor: "second-actor", Task: "payment-reconciliation", Used: []string{entityA},
		ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: 9}, "")
	r.drain(t)
	if v = r.list(t, discovery.ListFilter{})[0]; v.Status != learning.StatusEligible || v.DistinctActors != 2 {
		t.Fatalf("after a second actor = %+v", v)
	}
}

// TestPluggableDetectorKindStaysEligibleWithoutAGap shows how a later spec adds
// a detector kind: it implements learning.Detector, declares its KindSpec and
// shares the scanner and checkpoint. A kind that does not create gaps (here
// procedure-opportunity, owned by KF-30) reaches eligible and is never linked.
func TestPluggableDetectorKindStaysEligibleWithoutAGap(t *testing.T) {
	r := newRig(t)
	r.svc.Detectors = append(r.svc.Detectors, procedureDetector{})
	var s learningtest.Scenario
	for i := 1; i <= 3; i++ {
		s.Runs = append(s.Runs, learningtest.Run{ID: fmt.Sprintf("p%d", i), Actor: fmt.Sprintf("qe-%d", i), Task: "onboarding", Outcome: "success", OffsetMinutes: i})
	}
	r.ingest(t, s, "")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{Kind: learning.KindProcedureOpportunity})
	if len(views) != 1 || views[0].Status != learning.StatusEligible || views[0].DistinctRunCount != 3 {
		t.Fatalf("procedure candidates = %+v", views)
	}
	if res := r.dispatch(t); res.Claimed != 0 || r.gapCount(t) != 0 {
		t.Fatalf("dispatch = %+v gaps=%d", res, r.gapCount(t))
	}
	if v := r.list(t, discovery.ListFilter{Kind: learning.KindProcedureOpportunity})[0]; v.Status != learning.StatusEligible || v.GapID != "" {
		t.Fatalf("handed-off candidate = %+v", v)
	}
	if got := r.svc.Kinds[learning.KindProcedureOpportunity].Handoff; got != "KF-30" {
		t.Fatalf("handoff = %q", got)
	}
}

// procedureDetector is a stand-in for a later spec's detector: successful runs
// are a procedure opportunity, tracked apart from failures.
type procedureDetector struct{}

func (procedureDetector) Name() string { return "procedure-test" }

func (procedureDetector) Detect(run learning.Run) []learning.Signal {
	if run.Summary.Outcome != "success" || len(run.Events) == 0 {
		return nil
	}
	ev := run.Events[0]
	return []learning.Signal{{Kind: learning.KindProcedureOpportunity, Reason: "procedure_repeat", TaskKind: learning.SafeTask(run.Summary.TaskKind),
		Entity: learning.EntityNone, Release: "unknown", RunID: run.Summary.RunID, ActorID: run.Summary.ActorID, EventID: ev.ID,
		OccurredAt: ev.OccurredAt, Counted: true, Severity: learning.SeverityLow}}
}

var _ = uuid.Nil

// Test27DDuplicateOfAnOpenGapStartsTheCanonicalInvestigation: when the same
// problem is already an open gap, the detector's gap is linked to it as a
// duplicate and the investigation starts for the canonical gap, once.
func Test27DDuplicateOfAnOpenGapStartsTheCanonicalInvestigation(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	r.drain(t)
	view := r.list(t, discovery.ListFilter{})[0]
	detail, err := r.svc.Get(context.Background(), view.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A person already reported the same problem in the same words.
	existing := discovery.BuildReport(r.ws, detail.Candidate, r.svc.Settings)
	existing.ClientEventID, existing.AgentRunID = "manual-report", "run-manual"
	canonical, err := r.gaps.ReportAs(context.Background(), existing, "http", r.principal("qe-9"))
	if err != nil || canonical.State != domain.StateNew {
		t.Fatalf("existing gap = %+v err=%v", canonical, err)
	}
	r.dispatch(t)
	view = r.list(t, discovery.ListFilter{})[0]
	gap := gapDomain(t, r, view.GapID)
	if view.GapID == canonical.ID || gap.State != domain.StateDuplicate || gap.CanonicalID != canonical.ID {
		t.Fatalf("detector gap = %+v, canonical %s", gap, canonical.ID)
	}
	if calls := r.starter.calls(); len(calls) != 1 || calls[0] != canonical.ID {
		t.Fatalf("starts = %v, want the canonical gap %s", calls, canonical.ID)
	}
}
