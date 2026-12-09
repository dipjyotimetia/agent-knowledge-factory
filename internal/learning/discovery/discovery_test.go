package discovery_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
)

const entityA = "kb://banking/events/movement-lifecycle"

// Test27AThreeFailuresCreateOneCandidateAndGap: three independent matching
// knowledge-related failures create exactly one eligible candidate and one
// canonical gap that follows the existing curation path. Duplicate delivery
// and retries do not add to the count.
func Test27AThreeFailuresCreateOneCandidateAndGap(t *testing.T) {
	r := newRig(t)
	s := learningtest.Named("three-stale-refs")
	r.ingest(t, s, "")
	// A duplicate delivery of every event is accepted as duplicates.
	r.ingest(t, s, "")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 1 || views[0].Status != learning.StatusEligible || views[0].DistinctRunCount != 3 {
		t.Fatalf("candidates = %+v", views)
	}
	first := views[0]
	if first.Kind != learning.KindRecurringFailure || first.FailureClass != learning.ReasonStaleRef || first.Entity != entityA ||
		first.Scope != "payment-reconciliation" || first.ObservedRelease != learningtest.Revision || first.Severity != learning.SeverityHigh {
		t.Fatalf("candidate = %+v", first)
	}
	if first.Score != 3*10+20 {
		t.Fatalf("score = %d, want 50", first.Score)
	}
	res := r.dispatch(t)
	if res.Claimed != 1 || res.Created != 1 || res.Started != 1 || res.Backlog != 0 {
		t.Fatalf("dispatch = %+v", res)
	}
	if r.gapCount(t) != 1 {
		t.Fatalf("gaps = %d", r.gapCount(t))
	}
	view := r.list(t, discovery.ListFilter{})[0]
	if view.Status != learning.StatusLinked || view.LinkState != "started" || view.GapID == "" {
		t.Fatalf("after dispatch = %+v", view)
	}
	gap := gapDomain(t, r, view.GapID)
	if gap.State != domain.StateNew || gap.Report.ClientEventID != "candidate:"+view.ID || gap.Report.Category != domain.CategoryStaleInstruction ||
		gap.Report.Severity != "high" || len(gap.Report.KnowledgeRefs) != 1 || gap.Report.KnowledgeRefs[0] != entityA ||
		!strings.Contains(gap.Report.Summary, "Hypothesis") || !strings.Contains(gap.Report.Observed, "not a confirmed cause") {
		t.Fatalf("gap = %+v", gap)
	}
	if got := r.text(t, `SELECT agent_id FROM gap_reports WHERE id=$1`, view.GapID); got != "actor:detector" {
		t.Fatalf("agent = %s", got)
	}
	if calls := r.starter.calls(); len(calls) != 1 || calls[0] != view.GapID {
		t.Fatalf("starts = %v", calls)
	}
	// Re-scanning and re-dispatching change nothing: no second candidate, gap or start.
	r.drain(t)
	again := r.dispatch(t)
	if again.Claimed != 0 || again.Created != 0 || again.Started != 0 || r.gapCount(t) != 1 || len(r.starter.calls()) != 1 || len(r.list(t, discovery.ListFilter{})) != 1 {
		t.Fatalf("second pass = %+v gaps=%d", again, r.gapCount(t))
	}
	// A detector never publishes: no proposal exists.
	if n := r.count(t, `SELECT count(*) FROM proposals WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("proposals = %d", n)
	}
}

// Test27ARetriesAndMultipleSpansAreOneRun: a run that failed five times is one
// run. Two runs with retries stay below the threshold of three.
func Test27ARetriesAndMultipleSpansAreOneRun(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("retries-are-one-run"), "")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 1 || views[0].Status != learning.StatusObserved || views[0].DistinctRunCount != 2 || views[0].SignalCount < 2 {
		t.Fatalf("candidates = %+v", views)
	}
	if res := r.dispatch(t); res.Claimed != 0 || r.gapCount(t) != 0 {
		t.Fatalf("dispatch = %+v gaps=%d", res, r.gapCount(t))
	}
	// A third distinct run, not a third retry, crosses the threshold.
	r.ingestRun(t, learningtest.Run{ID: "r3", Actor: "qe-3", Task: "payment-reconciliation", Used: []string{entityA},
		ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: 30}, "")
	r.drain(t)
	if v := r.list(t, discovery.ListFilter{})[0]; v.Status != learning.StatusEligible || v.DistinctRunCount != 3 {
		t.Fatalf("after third run = %+v", v)
	}
}

// Test27AAllFixtureScenarios replays every deterministic scenario through
// PostgreSQL and checks the candidates and gaps against the fixture. This is
// the done criterion: knowledge hypotheses are found, infrastructure and
// unknown failures are abstained on.
func Test27AAllFixtureScenarios(t *testing.T) {
	for _, s := range learningtest.Scenarios() {
		t.Run(s.Name, func(t *testing.T) {
			r := newRig(t)
			r.ingest(t, s, "")
			r.drain(t)
			views := r.list(t, discovery.ListFilter{})
			if len(views) != len(s.Want) {
				t.Fatalf("candidates = %d, want %d: %+v", len(views), len(s.Want), views)
			}
			for _, w := range s.Want {
				var got *discovery.View
				for i, v := range views {
					if string(v.Kind) == w.Kind && string(v.FailureClass) == w.Reason && v.Entity == w.Entity &&
						v.ObservedRelease == w.Release && v.Scope == w.Task {
						got = &views[i]
					}
				}
				if got == nil {
					t.Fatalf("missing %+v in %+v", w, views)
				}
				if string(got.Status) != w.Status || got.DistinctRunCount != w.Distinct {
					t.Fatalf("%+v: status=%s distinct=%d", w, got.Status, got.DistinctRunCount)
				}
				for _, reason := range w.Reasons {
					found := false
					for _, have := range got.ReasonCodes {
						found = found || have == reason
					}
					if !found {
						t.Fatalf("%+v: reasons %v lack %s", w, got.ReasonCodes, reason)
					}
				}
			}
			r.dispatch(t)
			if r.gapCount(t) != s.Gaps {
				t.Fatalf("gaps = %d, want %d", r.gapCount(t), s.Gaps)
			}
		})
	}
}

// Test27BInfrastructureAndUnknownFailuresNeverCreateGaps: timeouts, auth errors
// and unclassified failures produce no candidate and no gap, and the status
// report shows them as non-knowledge classifications.
func Test27BInfrastructureAndUnknownFailuresNeverCreateGaps(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("infrastructure-only"), "")
	r.ingest(t, learningtest.Named("unknown-failures"), "u-")
	r.drain(t)
	if views := r.list(t, discovery.ListFilter{}); len(views) != 0 {
		t.Fatalf("candidates = %+v", views)
	}
	r.dispatch(t)
	if r.gapCount(t) != 0 || len(r.starter.calls()) != 0 {
		t.Fatalf("gaps = %d starts = %v", r.gapCount(t), r.starter.calls())
	}
	st, err := r.svc.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Counters["classified_tool_infra"] < 4 || st.Counters["classified_outcome_unknown"] < 5 {
		t.Fatalf("counters = %v", st.Counters)
	}
	for name := range st.Counters {
		for _, knowledge := range []string{"stale_ref", "retrieval_empty", "check_failed", "human_correction"} {
			if name == "classified_"+knowledge {
				t.Fatalf("knowledge classification %s without a knowledge signal", name)
			}
		}
	}
}

// Test27BMixedFailureReasonsStayUncertain: mixed failures remain uncertain
// unless a knowledge signal is present, and a retrieval miss confounded by an
// infrastructure failure is recorded but not counted.
func Test27BMixedFailureReasonsStayUncertain(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("confounded-retrieval-miss"), "")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 1 || views[0].Status != learning.StatusObserved || views[0].DistinctRunCount != 0 || views[0].SignalCount != 3 {
		t.Fatalf("candidates = %+v", views)
	}
	r.dispatch(t)
	if r.gapCount(t) != 0 {
		t.Fatal("an ambiguous candidate created a gap")
	}
	// A late completion that adds an infrastructure error flips a counted
	// signal to ambiguous: the flip is applied to the stored signal.
	r2 := newRig(t)
	run := learningtest.Run{ID: "r1", Actor: "qe-1", Task: "payment-reconciliation", ToolErrors: []string{"no_results"}, Outcome: "failure"}
	r2.ingestRun(t, run, "")
	r2.drain(t)
	if v := r2.list(t, discovery.ListFilter{})[0]; v.DistinctRunCount != 1 {
		t.Fatalf("before = %+v", v)
	}
	late := run
	late.ToolErrors = []string{"tool_timeout"}
	// Same run, new event IDs through a distinct prefix on the event but the same run ID.
	envs := late.Envelopes("")
	for i := range envs {
		envs[i].ClientEventID = "late-" + envs[i].ClientEventID
		envs[i].Sequence = new(*envs[i].Sequence + 100)
		envs[i].OccurredAt = learningtest.Base.Add(5 * time.Minute).Add(time.Duration(*envs[i].Sequence) * time.Second).Format(time.RFC3339Nano)
	}
	ingestEnvelopes(t, r2, "qe-1", envs[1:2])
	r2.drain(t)
	if v := r2.list(t, discovery.ListFilter{})[0]; v.DistinctRunCount != 0 {
		t.Fatalf("after the infrastructure error arrived = %+v", v)
	}
}

// Test27CLateEventWithinWindowIsDiscovered: an event that arrives after the
// checkpoint passed its neighbours is evaluated, an event outside the rolling
// window is ignored, and a completion that arrives late turns an in-progress
// run into a failed one.
func Test27CLateEventWithinWindowIsDiscovered(t *testing.T) {
	r := newRig(t)
	runs := learningtest.Named("three-stale-refs").Runs
	r.ingestRun(t, runs[0], "")
	r.ingestRun(t, runs[1], "")
	r.drain(t)
	if v := r.list(t, discovery.ListFilter{})[0]; v.Status != learning.StatusObserved || v.DistinctRunCount != 2 {
		t.Fatalf("before the late run = %+v", v)
	}
	// The third run occurred earlier than the first two but is received now.
	late := runs[2]
	late.OffsetMinutes = -300
	r.ingestRun(t, late, "")
	r.drain(t)
	v := r.list(t, discovery.ListFilter{})[0]
	if v.Status != learning.StatusEligible || v.DistinctRunCount != 3 {
		t.Fatalf("after the late run = %+v", v)
	}
	// A run that happened outside the 7 day window is ignored and counted.
	old := runs[2]
	old.ID, old.Actor, old.OffsetMinutes = "old", "qe-old", -10*24*60
	r.ingestRun(t, old, "")
	r.drain(t)
	if v2 := r.list(t, discovery.ListFilter{})[0]; v2.DistinctRunCount != 3 || v2.SignalCount != 3 {
		t.Fatalf("old run attached: %+v", v2)
	}
	st, _ := r.svc.Status(t.Context())
	if st.Counters["signals_out_of_window"] == 0 {
		t.Fatalf("counters = %v", st.Counters)
	}
	// A completion event that arrives after the failures makes the run failed.
	r3 := newRig(t)
	pending := []learningtest.Run{
		{ID: "a", Actor: "qe-1", Task: "refund-handling", Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, OffsetMinutes: 0},
		{ID: "b", Actor: "qe-2", Task: "refund-handling", Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, OffsetMinutes: 10},
		{ID: "c", Actor: "qe-3", Task: "refund-handling", Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, OffsetMinutes: 20},
	}
	for _, p := range pending {
		r3.ingestRun(t, p, "")
	}
	r3.drain(t)
	if n := len(r3.list(t, discovery.ListFilter{})); n != 0 {
		t.Fatalf("runs without completion produced %d candidates", n)
	}
	for _, p := range pending {
		done := p
		done.Outcome = "failure"
		envs := done.Envelopes("")
		completion := envs[len(envs)-1]
		ingestEnvelopes(t, r3, p.Actor, []experience.Envelope{completion})
	}
	r3.drain(t)
	if v := r3.list(t, discovery.ListFilter{})[0]; v.Status != learning.StatusEligible || v.DistinctRunCount != 3 {
		t.Fatalf("after completions = %+v", v)
	}
}

// Test27CRestartAndConcurrencyAreIdempotent: a failure before commit leaves the
// checkpoint and candidates untouched, a rewound checkpoint replays without
// duplicates, and concurrent scanners converge on one candidate.
func Test27CRestartAndConcurrencyAreIdempotent(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	boom := errors.New("crash before commit")
	r.svc.BeforeCommit = func() error { return boom }
	if _, err := r.svc.Scan(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("scan error = %v", err)
	}
	if n := r.count(t, `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("candidates written before commit: %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM detector_checkpoints WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("checkpoint written before commit: %d", n)
	}
	r.svc.BeforeCommit = nil
	r.drain(t)
	snapshot := func() string {
		return fmt.Sprintf("c=%d s=%d e=%d",
			r.count(t, `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1`, r.ws),
			r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws),
			r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='learning-candidate-eligible'`, r.ws))
	}
	want := snapshot()
	if want != "c=1 s=3 e=1" {
		t.Fatalf("snapshot = %s", want)
	}
	// A restarted worker whose checkpoint is behind the candidate writes.
	r.exec(t, `DELETE FROM detector_checkpoints WHERE workspace_id=$1`, r.ws)
	restarted := r.newService()
	for range 3 {
		if _, err := restarted.Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := snapshot(); got != want {
		t.Fatalf("replay changed state: %s, want %s", got, want)
	}
	// Two scanners racing from the same checkpoint converge on one candidate.
	r2 := newRig(t)
	r2.ingest(t, learningtest.Named("three-stale-refs"), "")
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() {
			svc := r2.newService()
			<-start
			_, errs[i] = svc.Scan(context.Background())
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, discovery.ErrStaleCheckpoint) {
			t.Fatal(err)
		}
	}
	r2.drain(t)
	if n := r2.count(t, `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1`, r2.ws); n != 1 {
		t.Fatalf("candidates = %d", n)
	}
	if n := r2.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r2.ws); n != 3 {
		t.Fatalf("signals = %d", n)
	}
}

// Test27CMissingStoreFailsWithoutAdvancing: an unconfigured store fails the
// scan and a cancelled context leaves the checkpoint where it was.
func Test27CMissingStoreFailsWithoutAdvancing(t *testing.T) {
	var none *discovery.Service
	if _, err := none.Scan(t.Context()); !errors.Is(err, discovery.ErrNotConfigured) {
		t.Fatalf("nil service: %v", err)
	}
	bare := &discovery.Service{WorkspaceID: "x", Settings: discovery.Settings{Enabled: true}}
	if _, err := bare.Scan(t.Context()); !errors.Is(err, discovery.ErrNotConfigured) {
		t.Fatalf("no store: %v", err)
	}
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.svc.Scan(ctx); err == nil {
		t.Fatal("cancelled scan succeeded")
	}
	cp, err := r.svc.Checkpoint(t.Context())
	if err != nil || !cp.Cursor.IsZero() {
		t.Fatalf("checkpoint = %+v err=%v", cp, err)
	}
	off := r.newService(func(s *discovery.Settings) { s.Enabled = false })
	if _, err := off.Scan(t.Context()); !errors.Is(err, discovery.ErrDisabled) {
		t.Fatalf("disabled scan: %v", err)
	}
}

// crashingGaps creates the gap and then fails once, as a worker that dies
// before it records the link would.
type crashingGaps struct {
	next  discovery.GapReporter
	mu    sync.Mutex
	crash bool
}

func (c *crashingGaps) ReportRecurrence(ctx context.Context, report domain.GapReport, p authPrincipal, recurrenceOf string) (domain.Gap, error) {
	gap, err := c.next.ReportRecurrence(ctx, report, p, recurrenceOf)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil && c.crash {
		c.crash = false
		return domain.Gap{}, errors.New("worker died")
	}
	return gap, err
}

// Test27COutboxRecoversAfterCrash: the candidate-to-gap link is written
// atomically with the claim. A crash after the claim, after the gap was created
// and while the queue was unavailable each recover to exactly one gap and one
// started investigation.
func Test27COutboxRecoversAfterCrash(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	r.drain(t)
	// Crash right after the claim: the link exists, no gap does.
	claimed, err := r.svc.Claim(t.Context())
	if err != nil || claimed != 1 {
		t.Fatalf("claim = %d err=%v", claimed, err)
	}
	v := r.list(t, discovery.ListFilter{})[0]
	if v.Status != learning.StatusLinked || v.LinkState != "pending" || v.GapID != "" || r.gapCount(t) != 0 {
		t.Fatalf("after claim = %+v gaps=%d", v, r.gapCount(t))
	}
	// A restarted worker creates the gap, but dies before it records it.
	crash := &crashingGaps{next: r.gaps, crash: true}
	worker := r.newService()
	worker.Gaps = crash
	if _, err := worker.Dispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.gapCount(t) != 1 {
		t.Fatalf("gap not created: %d", r.gapCount(t))
	}
	if v = r.list(t, discovery.ListFilter{})[0]; v.LinkState != "pending" {
		t.Fatalf("link after crash = %+v", v)
	}
	// The queue is down on the next attempt: the gap is recorded, not started.
	r.starter.set(true)
	worker = r.newService()
	if _, err := worker.Dispatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v = r.list(t, discovery.ListFilter{})[0]; v.LinkState != "created" || v.GapID == "" || len(r.starter.calls()) != 0 {
		t.Fatalf("link with queue down = %+v", v)
	}
	// A long queue outage never parks the link: the gap exists and stays queued
	// for the next dispatch, however many attempts have failed.
	for range discovery.MaxLinkAttempts + 2 {
		if res, err := r.newService().Dispatch(t.Context()); err != nil || res.Failed != 0 || res.Started != 0 {
			t.Fatalf("dispatch during the outage = %+v err=%v", res, err)
		}
	}
	if v = r.list(t, discovery.ListFilter{})[0]; v.LinkState != "created" {
		t.Fatalf("link after a long outage = %+v", v)
	}
	r.starter.set(false)
	if res, err := r.newService().Dispatch(t.Context()); err != nil || res.Started != 1 {
		t.Fatalf("recovery dispatch = %+v err=%v", res, err)
	}
	v = r.list(t, discovery.ListFilter{})[0]
	if v.LinkState != "started" || r.gapCount(t) != 1 || len(r.starter.calls()) != 1 || r.starter.calls()[0] != v.GapID {
		t.Fatalf("final = %+v gaps=%d starts=%v", v, r.gapCount(t), r.starter.calls())
	}
	if n := r.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND client_event_id=$2`, r.ws, "candidate:"+v.ID); n != 1 {
		t.Fatalf("gaps for the candidate = %d", n)
	}
}

// Test27DDistinctEntitiesTasksAndReleasesDoNotMerge is covered by the fixture
// scenarios; this test pins the family link: the same hypothesis at a second
// release is a separate candidate with its own evidence, linked to the first.
func Test27DRecurrenceLinksPriorVerifiedGapWithoutResettingIt(t *testing.T) {
	r := newRig(t)
	const release2 = "9d8c7b6a5f4e3d2c1b0a99887766554433221100"
	first := learningtest.Named("three-stale-refs")
	r.ingest(t, first, "")
	r.drain(t)
	r.dispatch(t)
	v1 := r.list(t, discovery.ListFilter{})[0]
	if v1.GapID == "" {
		t.Fatal("no gap for the first candidate")
	}
	// The gap is fixed and verified at the first release.
	r.exec(t, `UPDATE gap_reports SET state='verified', proof_kind='retrieval' WHERE workspace_id=$1 AND id=$2`, r.ws, v1.GapID)
	eventsBefore := r.count(t, `SELECT count(*) FROM gap_events WHERE workspace_id=$1 AND gap_id=$2`, r.ws, v1.GapID)

	// The same entity fails again at a later release.
	var again learningtest.Scenario
	for i := 1; i <= 3; i++ {
		again.Runs = append(again.Runs, learningtest.Run{ID: fmt.Sprintf("n%d", i), Actor: fmt.Sprintf("qe-%d", i), Task: "payment-reconciliation",
			Release: release2, Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: 60 + i})
	}
	r.ingest(t, again, "")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 2 {
		t.Fatalf("candidates = %+v", views)
	}
	var v2 discovery.View
	for _, v := range views {
		if v.ID != v1.ID {
			v2 = v
		}
	}
	if v2.Signature == v1.Signature || v2.Family != v1.Family || v2.ObservedRelease != release2 || v2.PriorCandidateID != v1.ID || v2.DistinctRunCount != 3 {
		t.Fatalf("second candidate = %+v", v2)
	}
	// The first candidate keeps only its own release's evidence.
	if d, err := r.svc.Get(t.Context(), v1.ID); err != nil || len(d.Signals) != 3 || d.SignalCount != 3 {
		t.Fatalf("first candidate evidence = %+v err=%v", d, err)
	}
	// Reads carry the derived reviewer labels (ADR 0025); they are not stored.
	for _, v := range views {
		if v.FindingKind != learning.FindingOf(v.Candidate) || v.Support == nil || *v.Support != learning.SupportOf(v.Candidate) {
			t.Fatalf("labels of %s = %s %+v", v.ID, v.FindingKind, v.Support)
		}
	}
	r.dispatch(t)
	for _, v := range r.list(t, discovery.ListFilter{Status: learning.StatusLinked}) {
		if v.ID != v1.ID {
			v2 = v
		}
	}
	if v2.GapID == "" || v2.RecurrenceOf != v1.GapID {
		t.Fatalf("recurrence link = %+v, want %s", v2, v1.GapID)
	}
	if got := r.text(t, `SELECT recurrence_of::text FROM gap_reports WHERE id=$1`, v2.GapID); got != v1.GapID {
		t.Fatalf("gap recurrence_of = %s", got)
	}
	// The earlier gap keeps its state and history: it was not reset or reopened.
	if got := r.text(t, `SELECT state FROM gap_reports WHERE id=$1`, v1.GapID); got != "verified" {
		t.Fatalf("earlier gap state = %s", got)
	}
	if n := r.count(t, `SELECT count(*) FROM gap_events WHERE workspace_id=$1 AND gap_id=$2`, r.ws, v1.GapID); n != eventsBefore {
		t.Fatalf("earlier gap history changed: %d != %d", n, eventsBefore)
	}
	if g := gapDomain(t, r, v2.GapID); g.State != domain.StateNew {
		t.Fatalf("recurrence gap state = %s", g.State)
	}
}

// Test27EQuotaLeavesBacklogInScoreOrder: with a quota of two new gaps a day,
// three eligible candidates produce two gaps, the best scores first with ties
// in signature order, and the third stays eligible until the quota resets.
func Test27EQuotaLeavesBacklogInScoreOrder(t *testing.T) {
	r := newRig(t, func(s *discovery.Settings) { s.MaxNewGaps = 2 })
	mk := func(task string, reason []string, check string, offset int) learningtest.Scenario {
		var s learningtest.Scenario
		for i := 1; i <= 3; i++ {
			s.Runs = append(s.Runs, learningtest.Run{ID: fmt.Sprintf("%s-%d", task, i), Actor: fmt.Sprintf("qe-%d", i), Task: task,
				Used: []string{entityA}, ToolErrors: reason, Check: check, Outcome: "failure", OffsetMinutes: offset + i})
		}
		return s
	}
	high := mk("task-high", []string{"knowledge_stale"}, "", 0) // stale_ref: high severity, score 50
	mediumA := mk("task-aaa", nil, "failure", 10)               // check_failed: medium, score 40
	mediumB := mk("task-bbb", nil, "failure", 20)               // check_failed: medium, score 40
	for _, s := range []learningtest.Scenario{mediumB, mediumA, high} {
		r.ingest(t, s, "")
	}
	r.drain(t)
	if n := len(byStatus(r.list(t, discovery.ListFilter{}), learning.StatusEligible)); n != 3 {
		t.Fatalf("eligible = %d", n)
	}
	res := r.dispatch(t)
	if res.Claimed != 2 || res.Created != 2 || res.Backlog != 1 || res.QuotaRemaining != 0 {
		t.Fatalf("dispatch = %+v", res)
	}
	linked := byStatus(r.list(t, discovery.ListFilter{}), learning.StatusLinked)
	tasks := map[string]bool{}
	for _, v := range linked {
		tasks[v.Scope] = true
	}
	if len(linked) != 2 || !tasks["task-high"] {
		t.Fatalf("linked = %+v", linked)
	}
	backlog := byStatus(r.list(t, discovery.ListFilter{}), learning.StatusEligible)
	if len(backlog) != 1 || backlog[0].GapID != "" {
		t.Fatalf("backlog = %+v", backlog)
	}
	// Equal scores are ordered by signature, so the winner is deterministic.
	var tied []discovery.View
	for _, v := range r.list(t, discovery.ListFilter{}) {
		if v.Score == 40 {
			tied = append(tied, v)
		}
	}
	lower, higher := tied[0], tied[1]
	if lower.Signature > higher.Signature {
		lower, higher = higher, lower
	}
	if lower.Status != learning.StatusLinked || higher.Status != learning.StatusEligible {
		t.Fatalf("tie order: lower=%s higher=%s", lower.Status, higher.Status)
	}
	// The backlog is not dropped: more dispatches today still create nothing.
	if again := r.dispatch(t); again.Claimed != 0 || again.Backlog != 1 || r.gapCount(t) != 2 {
		t.Fatalf("again = %+v gaps=%d", again, r.gapCount(t))
	}
	st, err := r.svc.Status(t.Context())
	if err != nil || st.EligibleBacklog != 1 || st.QuotaRemaining != 0 || st.GapsLast24h != 2 {
		t.Fatalf("status = %+v err=%v", st, err)
	}
	// After the quota window the backlog drains.
	r.discClock.set(r.discClock.now().Add(25 * time.Hour))
	if res := r.dispatch(t); res.Claimed != 1 || res.Backlog != 0 || r.gapCount(t) != 3 {
		t.Fatalf("next day = %+v gaps=%d", res, r.gapCount(t))
	}
}

// Test27EDismissalIsOperatorOnlyAuditedAndNotReopenedBySameSignals: the runtime
// role cannot dismiss, an operator can with a reason, the decision is audited,
// the same events cannot reopen the candidate and genuinely new evidence starts
// a linked successor that has to reach the threshold by itself.
func Test27EDismissalIsOperatorOnlyAuditedAndNotReopenedBySameSignals(t *testing.T) {
	r := newRig(t)
	s := learningtest.Named("retries-are-one-run") // two runs: observed
	r.ingest(t, s, "")
	r.drain(t)
	v := r.list(t, discovery.ListFilter{})[0]
	ctx := t.Context()
	if err := r.svc.Dismiss(ctx, v.ID, "ops-lead", "known-issue", ""); !errors.Is(err, discovery.ErrOperatorRequired) {
		t.Fatalf("runtime dismissal = %v", err)
	}
	op := r.newService()
	op.DB = testutil.OpenOperator(t)
	for _, bad := range []struct{ id, who, reason, note string }{
		{v.ID, "ops-lead", "because", ""}, {v.ID, "ops-lead", "known-issue", strings.Repeat("x", 201)},
		{v.ID, "system", "known-issue", ""}, {v.ID, "ops-lead", "known-issue", "token=abcd1234efgh5678"},
	} {
		if err := op.Dismiss(ctx, bad.id, bad.who, bad.reason, bad.note); !errors.Is(err, discovery.ErrInvalidInput) {
			t.Fatalf("dismiss %+v = %v", bad, err)
		}
	}
	if err := op.Dismiss(ctx, "00000000-0000-0000-0000-000000000000", "ops-lead", "known-issue", ""); !errors.Is(err, discovery.ErrNotFound) {
		t.Fatalf("unknown candidate = %v", err)
	}
	if err := op.Dismiss(ctx, v.ID, "ops-lead", "known-issue", "expected during the migration"); err != nil {
		t.Fatal(err)
	}
	if err := op.Dismiss(ctx, v.ID, "ops-lead", "known-issue", ""); !errors.Is(err, discovery.ErrNotDismissable) {
		t.Fatalf("second dismissal = %v", err)
	}
	d := r.list(t, discovery.ListFilter{Status: learning.StatusDismissed})
	if len(d) != 1 || d[0].DismissReason != "known-issue" || d[0].DismissedBy != "ops-lead" || d[0].DismissedAt == nil {
		t.Fatalf("dismissed = %+v", d)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='learning-candidate-dismissed' AND actor='ops-lead' AND object_id=$2`, r.ws, v.ID); n != 1 {
		t.Fatalf("dismissal audit = %d", n)
	}
	// The database refuses to reopen it, even for a direct update.
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgxTx) error {
		_, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='observed', dismissed_at=NULL, dismissed_by=NULL, dismiss_reason_code=NULL WHERE workspace_id=$1`, r.ws)
		return err
	}); err == nil {
		t.Fatal("a dismissed candidate was reopened")
	}
	// The same events, replayed from the start, attach to nothing.
	r.exec(t, `DELETE FROM detector_checkpoints WHERE workspace_id=$1`, r.ws)
	r.drain(t)
	if views := r.list(t, discovery.ListFilter{}); len(views) != 1 || views[0].Status != learning.StatusDismissed || views[0].SignalCount != 2 {
		t.Fatalf("replay reopened or duplicated: %+v", views)
	}
	// New evidence starts a successor. One new run does not reach the threshold.
	r.ingestRun(t, learningtest.Run{ID: "fresh-1", Actor: "qe-9", Task: "payment-reconciliation", Used: []string{entityA},
		ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: 40}, "")
	r.drain(t)
	views := r.list(t, discovery.ListFilter{})
	if len(views) != 2 {
		t.Fatalf("candidates = %+v", views)
	}
	succ := byStatus(views, learning.StatusObserved)
	if len(succ) != 1 || succ[0].DistinctRunCount != 1 || succ[0].PriorCandidateID != v.ID {
		t.Fatalf("successor = %+v", succ)
	}
}

// Test27EExpiryIsAuditedKeepsLinkedReceiptsAndDoesNotReopen: an idle candidate
// expires after the window and grace with an audit record, a linked candidate
// is never expired, and the expired candidate's events cannot reattach.
func Test27EExpiryIsAuditedKeepsLinkedReceiptsAndDoesNotReopen(t *testing.T) {
	r := newRig(t, func(s *discovery.Settings) { s.Window, s.Grace = 2*time.Hour, time.Hour })
	r.discClock.set(learningtest.Base.Add(2 * time.Hour))
	r.ingest(t, learningtest.Named("three-stale-refs"), "")        // eligible then linked
	r.ingest(t, learningtest.Named("retries-are-one-run"), "obs-") // observed, other task? same signature, shared candidate
	var obs learningtest.Scenario
	obs.Runs = []learningtest.Run{{ID: "o1", Actor: "qe-7", Task: "refund-handling", Used: []string{entityA}, ToolErrors: []string{"knowledge_stale"}, Outcome: "failure", OffsetMinutes: 5}}
	r.ingest(t, obs, "")
	r.drain(t)
	r.dispatch(t)
	linked := byStatus(r.list(t, discovery.ListFilter{}), learning.StatusLinked)
	observed := byStatus(r.list(t, discovery.ListFilter{}), learning.StatusObserved)
	if len(linked) != 1 || len(observed) != 1 {
		t.Fatalf("linked=%d observed=%d: %+v", len(linked), len(observed), r.list(t, discovery.ListFilter{}))
	}
	// Three hours later every signal is older than window + grace.
	r.discClock.set(learningtest.Base.Add(5 * time.Hour))
	res, err := r.svc.Expire(t.Context())
	if err != nil || res.Expired != 1 {
		t.Fatalf("expire = %+v err=%v", res, err)
	}
	if got := byStatus(r.list(t, discovery.ListFilter{}), learning.StatusExpired); len(got) != 1 || got[0].ID != observed[0].ID || got[0].ExpiredAt == nil {
		t.Fatalf("expired = %+v", got)
	}
	if got := byStatus(r.list(t, discovery.ListFilter{}), learning.StatusLinked); len(got) != 1 || got[0].GapID == "" {
		t.Fatalf("linked candidate lost its receipt: %+v", got)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='learning-candidate-expired' AND object_id=$2`, r.ws, observed[0].ID); n != 1 {
		t.Fatalf("expiry audit = %d", n)
	}
	// The same events, back inside the window, do not reopen the expired candidate.
	r.discClock.set(learningtest.Base.Add(2 * time.Hour))
	r.exec(t, `DELETE FROM detector_checkpoints WHERE workspace_id=$1`, r.ws)
	r.drain(t)
	if n := r.count(t, `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1`, r.ws); n != 2 {
		t.Fatalf("expired candidate was reopened or duplicated: %d", n)
	}
	if again, err := r.svc.Expire(t.Context()); err != nil || again.Expired != 0 {
		t.Fatalf("second expire = %+v err=%v", again, err)
	}
}

// Test27ERetentionRemovesIdleCandidatesButKeepsLinkedReceipts: the retention
// pass deletes candidates that never produced a gap once they are older than
// the workspace retention. A candidate with a gap link is the receipt for that
// gap and stays, with its evidence rows.
func Test27ERetentionRemovesIdleCandidatesButKeepsLinkedReceipts(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	r.ingest(t, learningtest.Named("one-correction"), "c-")
	r.drain(t)
	r.dispatch(t)
	if n := len(r.list(t, discovery.ListFilter{})); n != 2 {
		t.Fatalf("candidates = %d", n)
	}
	// The fixture clock is fixed in the past, while retention compares with the
	// database clock. Mark the candidates as just touched so the first pass
	// tests recency rather than the age of the fixture date.
	r.exec(t, `UPDATE learning_candidates SET updated_at = now() WHERE workspace_id=$1`, r.ws)
	if err := r.app.EnforceRetention(t.Context(), r.ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(r.list(t, discovery.ListFilter{})); n != 2 {
		t.Fatalf("retention removed a recent candidate: %d", n)
	}
	r.exec(t, `UPDATE learning_candidates SET updated_at = now() - interval '31 days' WHERE workspace_id=$1`, r.ws)
	if err := r.app.EnforceRetention(t.Context(), r.ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	left := r.list(t, discovery.ListFilter{})
	if len(left) != 1 || left[0].Status != learning.StatusLinked || left[0].GapID == "" {
		t.Fatalf("after retention = %+v", left)
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1`, r.ws); n != 3 {
		t.Fatalf("signals of the linked candidate = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='retain-learning'`, r.ws); n != 1 {
		t.Fatalf("retention audit = %d", n)
	}
}

// Test27CPermanentRejectionParksTheLinkWithoutLoopingForever: a report the gap
// service refuses is parked as failed with a fixed code and an audit record,
// the candidate stays linked, and dispatch does not retry it.
func Test27CPermanentRejectionParksTheLinkWithoutLoopingForever(t *testing.T) {
	r := newRig(t)
	r.ingest(t, learningtest.Named("three-stale-refs"), "")
	r.drain(t)
	worker := r.newService()
	worker.Gaps = refusingGaps{}
	res, err := worker.Dispatch(t.Context())
	if err != nil || res.Failed != 1 || res.Created != 0 {
		t.Fatalf("dispatch = %+v err=%v", res, err)
	}
	v := r.list(t, discovery.ListFilter{})[0]
	if v.Status != learning.StatusLinked || v.LinkState != "failed" || r.gapCount(t) != 0 {
		t.Fatalf("candidate = %+v gaps=%d", v, r.gapCount(t))
	}
	if code := r.text(t, `SELECT last_error_code FROM candidate_gap_links WHERE workspace_id=$1`, r.ws); code != "rejected-secret" {
		t.Fatalf("code = %s", code)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='learning-link-failed'`, r.ws); n != 1 {
		t.Fatalf("audit = %d", n)
	}
	if again, err := r.svc.Dispatch(t.Context()); err != nil || again.Created != 0 || again.Failed != 0 {
		t.Fatalf("retried a parked link: %+v err=%v", again, err)
	}
}

type refusingGaps struct{}

func (refusingGaps) ReportRecurrence(context.Context, domain.GapReport, authPrincipal, string) (domain.Gap, error) {
	return domain.Gap{}, gaps.ErrSecret
}
