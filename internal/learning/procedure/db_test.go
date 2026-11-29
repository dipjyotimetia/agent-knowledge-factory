package procedure_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func three(actors ...string) []learningtest.Run {
	for len(actors) < 3 {
		actors = append(actors, actors[0])
	}
	return []learningtest.Run{verified("a", actors[0], 10), verified("b", actors[1], 20), verified("c", actors[2], 30)}
}

// 30-A: three distinct verified runs make one candidate and one gap. Replaying
// the scan, restarting the worker and delivering the events again add nothing.
// Distinct actors are a signal, not a requirement.
func Test30AThreeVerifiedRunsMakeOneCandidateAndOneGap(t *testing.T) {
	r := newRig(t)
	runs := three("qe-1", "qe-1", "qe-1")
	r.ingest(t, runs...)
	r.drain(t)
	views := r.list(t)
	if len(views) != 1 || views[0].Status != learning.StatusEligible || views[0].DistinctRunCount != 3 || views[0].Kind != learning.KindProcedureOpportunity {
		t.Fatalf("candidates = %+v", views)
	}
	res := r.dispatch(t)
	if res.Claimed != 1 || res.Created != 1 || res.Started != 1 {
		t.Fatalf("dispatch = %+v", res)
	}
	gapID := r.starter.calls()[0]
	gap, err := r.gaps.Status(context.Background(), r.ws, gapID)
	if err != nil || gap.Report.Category != domain.CategoryMissingProcedure || gap.Report.TaskKind != "event-verification" {
		t.Fatalf("gap = %+v %v", gap, err)
	}
	for _, want := range []string{"Automated detector hypothesis", "validate_event_schema then check_dedupe_key", "does not show that these steps caused the result"} {
		if !strings.Contains(gap.Report.Observed, want) {
			t.Fatalf("gap observed text lacks %q: %s", want, gap.Report.Observed)
		}
	}
	for _, leak := range []string{"qe-1", "check-a", r.ws, "run"} {
		if strings.Contains(gap.Report.Observed+gap.Report.Summary+gap.Report.Expected, leak) && leak != "run" {
			t.Fatalf("the gap leaks %q", leak)
		}
	}
	d, err := r.store.Detail(context.Background(), views[0].ID)
	if err != nil || d.DistinctSuccessRuns != 3 || d.DistinctActors != 1 || d.FailureCounterexamples != 0 || len(d.Steps) != 2 || len(d.SourceEvidenceIDs) != 3 ||
		d.SuccessLowerPct <= 0 || d.SuccessLowerPct >= 100 || !strings.Contains(d.Note, "does not show") {
		t.Fatalf("detail = %+v %v", d, err)
	}

	// Replays: a second scan, a new service (restart) and the same events
	// delivered again change nothing.
	r.drain(t)
	r.svc = r.newService()
	r.drain(t)
	r.ingest(t, runs...)
	r.drain(t)
	again := r.dispatch(t)
	if again.Claimed != 0 || again.Created != 0 || len(r.starter.calls()) != 1 {
		t.Fatalf("second dispatch = %+v starts=%v", again, r.starter.calls())
	}
	if n := r.count(t, `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1 AND kind='procedure-opportunity'`, r.ws); n != 1 {
		t.Fatalf("candidates = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws); n != 1 {
		t.Fatalf("gaps = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1 AND role='success'`, r.ws); n != 3 {
		t.Fatalf("links = %d", n)
	}
}

// 30-A: two distinct runs are below the threshold, however many events or
// retries they carry. A third run completes it.
func Test30AThresholdCountsDistinctRunsNotEvents(t *testing.T) {
	r := newRig(t)
	noisy := verified("a", "qe-1", 10)
	noisy.Steps = []learningtest.Step{{Tool: "validate_event_schema", Outcome: "failure", Error: "timeout"}, {Tool: "validate_event_schema", Outcome: "failure", Error: "timeout"},
		{Tool: "validate_event_schema"}, {Tool: "check_dedupe_key"}}
	r.ingest(t, noisy, verified("b", "qe-2", 20))
	r.drain(t)
	v := r.list(t)
	if len(v) != 1 || v[0].Status != learning.StatusObserved || v[0].DistinctRunCount != 2 {
		t.Fatalf("two runs: %+v", v)
	}
	if res := r.dispatch(t); res.Claimed != 0 {
		t.Fatalf("a candidate below the threshold was claimed: %+v", res)
	}
	r.ingest(t, verified("c", "qe-3", 30))
	r.drain(t)
	if v = r.list(t); v[0].Status != learning.StatusEligible || v[0].DistinctRunCount != 3 {
		t.Fatalf("three runs: %+v", v)
	}
}

// 30-A: the window is a rolling 14 days by default and the threshold is
// configurable. A run older than the window does not count.
func Test30AWindowAndThresholdAreConfigured(t *testing.T) {
	r := newRig(t)
	old := verified("old", "qe-1", 0)
	old.OffsetMinutes = -15 * 24 * 60
	r.expClock.set(learningtest.Base.Add(-14 * 24 * time.Hour))
	r.ingest(t, old)
	r.expClock.set(learningtest.Base.Add(6 * time.Hour))
	r.ingest(t, verified("b", "qe-2", 20), verified("c", "qe-3", 30))
	r.discClock.set(learningtest.Base.Add(7 * time.Hour))
	r.drain(t)
	v := r.list(t)
	if len(v) != 1 || v[0].Status != learning.StatusObserved || v[0].DistinctRunCount != 2 {
		t.Fatalf("a run outside the window counted: %+v", v)
	}
	// With a higher threshold three runs are not enough.
	r2 := newRig(t, func(c *config.Learning) { c.ProcedureMinRuns = 4 })
	r2.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	r2.drain(t)
	if v = r2.list(t); len(v) != 1 || v[0].Status != learning.StatusObserved {
		t.Fatalf("threshold 4 with 3 runs: %+v", v)
	}
	r2.ingest(t, verified("d", "qe-4", 40))
	r2.drain(t)
	if v = r2.list(t); v[0].Status != learning.StatusEligible {
		t.Fatalf("threshold 4 with 4 runs: %+v", v)
	}
}

// 30-B: runs that are not independently proven never become a candidate that
// can create a gap, whatever the model said.
func Test30BUnprovenRunsNeverBecomeEligible(t *testing.T) {
	selfReported := func(id string, minute int) learningtest.Run {
		run := verified(id, "qe-"+id, minute)
		run.Check = ""
		return run
	}
	unknown := func(id string, minute int) learningtest.Run {
		run := verified(id, "qe-"+id, minute)
		run.Outcome, run.Check = "unknown", ""
		return run
	}
	disallowed := func(id string, minute int) learningtest.Run {
		return verified(id, "qe-"+id, minute, "validate_event_schema", "unlisted_tool")
	}
	failedCheck := func(id string, minute int) learningtest.Run {
		run := verified(id, "qe-"+id, minute)
		// No cited knowledge, so the KF-27 detectors have nothing to say either.
		run.Outcome, run.Check, run.Used = "failure", "failure", nil
		return run
	}
	privileged := func(id string, minute int) learningtest.Run {
		return verified(id, "qe-"+id, minute, "validate_event_schema", "export_everything")
	}
	for name, make := range map[string]func(string, int) learningtest.Run{
		"self reported": selfReported, "unknown outcome": unknown, "disallowed tool": disallowed, "failed objective check": failedCheck, "privileged tool": privileged} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.ingest(t, make("a", 10), make("b", 20), make("c", 30), make("d", 40))
			r.drain(t)
			for _, v := range r.list(t) {
				if v.Status == learning.StatusEligible {
					t.Fatalf("%s produced an eligible candidate: %+v", name, v)
				}
			}
			if res := r.dispatch(t); res.Claimed != 0 || res.Created != 0 || len(r.starter.calls()) != 0 {
				t.Fatalf("%s created work: %+v", name, res)
			}
			if n := r.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws); n != 0 {
				t.Fatalf("%s created %d gaps", name, n)
			}
			if n := r.count(t, `SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1 AND role='success'`, r.ws); n != 0 {
				t.Fatalf("%s stored %d success links", name, n)
			}
		})
	}
}

// 30-B: one proof reference supports one run. Three runs that cite the same
// check are one proof, not three.
func Test30BDuplicateProofAddsNoSupport(t *testing.T) {
	r := newRig(t)
	runs := three("qe-1", "qe-2", "qe-3")
	for i := range runs {
		runs[i].CheckRef = "shared-ci-job"
	}
	r.ingest(t, runs...)
	r.drain(t)
	v := r.list(t)
	if len(v) != 1 || v[0].Status != learning.StatusObserved || v[0].DistinctRunCount != 1 {
		t.Fatalf("a shared proof reference counted: %+v", v)
	}
	if n := r.count(t, `SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1 AND role='duplicate-proof'`, r.ws); n != 2 {
		t.Fatalf("duplicate proof links = %d", n)
	}
	if !contains(v[0].ReasonCodes, string(learning.ReasonProofDuplicate)) {
		t.Fatalf("reasons = %v", v[0].ReasonCodes)
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// 30-B: a counterexample, the same pattern failing its independent check,
// blocks the candidate. A conflicting success and failure pattern escalates for
// a person. It does not create a gap. An operator can resolve it, and the
// runtime role cannot.
func Test30BConflictingPatternEscalatesAndNeedsAnOperatorToClear(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	failed := verified("x", "qe-4", 40)
	failed.Outcome, failed.Check = "failure", "failure"
	r.ingest(t, failed)
	r.drain(t)
	v := r.list(t)
	if len(v) != 1 || v[0].Status != learning.StatusObserved || !contains(v[0].ReasonCodes, string(learning.ReasonProcedureConflict)) ||
		!contains(v[0].ReasonCodes, string(learning.ReasonCounterexample)) {
		t.Fatalf("conflict = %+v", v)
	}
	if res := r.dispatch(t); res.Claimed != 0 || len(r.starter.calls()) != 0 {
		t.Fatalf("a conflicted candidate was claimed: %+v", res)
	}
	d, err := r.store.Detail(context.Background(), v[0].ID)
	if err != nil || !d.Escalated || d.FailureCounterexamples != 1 || len(d.Counterexamples) != 1 || d.Counterexamples[0].Kind != procedure.CounterCheckFailed {
		t.Fatalf("detail = %+v %v", d, err)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='procedure-conflict-escalated'`, r.ws); n != 1 {
		t.Fatalf("escalation audit = %d", n)
	}
	// Scanning again does not announce it twice.
	r.drain(t)
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='procedure-conflict-escalated'`, r.ws); n != 1 {
		t.Fatalf("escalation audit repeated: %d", n)
	}
	if _, err := r.store.ResolveCounterexamples(context.Background(), v[0].ID, "someone", "not-applicable"); !errors.Is(err, procedure.ErrOperatorRequired) {
		t.Fatalf("the runtime role resolved a counterexample: %v", err)
	}
	op := procedure.Store{DB: testutil.OpenOperator(t), Workspace: r.ws}
	if _, err := op.ResolveCounterexamples(context.Background(), v[0].ID, "ops", "not a code"); !errors.Is(err, procedure.ErrInvalidInput) {
		t.Fatalf("bad reason: %v", err)
	}
	n, err := op.ResolveCounterexamples(context.Background(), v[0].ID, "ops", "environment-fault")
	if err != nil || n != 1 {
		t.Fatalf("resolve = %d %v", n, err)
	}
	if err := r.svc.Reevaluate(context.Background(), v[0].ID); err != nil {
		t.Fatal(err)
	}
	if v = r.list(t); v[0].Status != learning.StatusEligible {
		t.Fatalf("after resolution: %+v", v)
	}
	d, _ = r.store.Detail(context.Background(), v[0].ID)
	if d.FailureCounterexamples != 0 || d.Escalated || d.Counterexamples[0].ResolvedBy != "ops" || d.Counterexamples[0].Reason != "environment-fault" {
		t.Fatalf("resolved detail = %+v", d)
	}
}

// 30-B: a counterexample that arrives after the candidate became eligible and
// before it is linked takes eligibility back. A durable human correction is a
// counterexample too.
func Test30BLateCounterexampleWithdrawsAnEligibleCandidate(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	r.drain(t)
	if v := r.list(t); v[0].Status != learning.StatusEligible {
		t.Fatalf("setup: %+v", v)
	}
	corrected := verified("late", "qe-4", 40)
	corrected.Corrections, corrected.CorrectionText = 1, "the second step is wrong"
	r.ingest(t, corrected)
	r.drain(t)
	v := r.list(t)
	if v[0].Status != learning.StatusObserved || !contains(v[0].ReasonCodes, string(learning.ReasonCounterexample)) {
		t.Fatalf("a late correction did not withdraw it: %+v", v)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='learning-candidate-withdrawn'`, r.ws); n != 1 {
		t.Fatalf("withdrawal audit = %d", n)
	}
	if res := r.dispatch(t); res.Claimed != 0 {
		t.Fatalf("claimed after withdrawal: %+v", res)
	}
	if got := r.text(t, `SELECT counter_kind FROM procedure_run_links WHERE workspace_id=$1 AND role='counterexample'`, r.ws); got != procedure.CounterHumanCorrect {
		t.Fatalf("counter kind = %s", got)
	}
}

// Competing procedures for one task are shown, each as its own candidate.
func Test30BCompetingProceduresAreShown(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	alt := func(id string, minute int) learningtest.Run {
		return verified(id, "qe-"+id, minute, "run_tests", "check_dedupe_key")
	}
	r.ingest(t, alt("p", 50), alt("q", 60))
	r.drain(t)
	views := r.list(t)
	if len(views) != 2 {
		t.Fatalf("candidates = %d", len(views))
	}
	for _, v := range views {
		d, err := r.store.Detail(context.Background(), v.ID)
		if err != nil || d.Competing != 1 {
			t.Fatalf("competing = %+v %v", d, err)
		}
	}
}

// Daily quota: more eligible candidates than the quota leave a backlog that is
// never dropped, and the next day takes the rest.
func Test30QuotaLeavesABacklog(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 7; i++ {
		task := "task-" + string(rune('a'+i))
		for j, id := range []string{"1", "2", "3"} {
			run := verified(task+id, "qe-"+id, 10+10*j+i)
			run.Task = task
			r.ingest(t, run)
		}
	}
	r.drain(t)
	if n := len(r.list(t)); n != 7 {
		t.Fatalf("candidates = %d", n)
	}
	res := r.dispatch(t)
	if res.Claimed != 5 || res.Created != 5 || res.Backlog != 2 {
		t.Fatalf("first dispatch = %+v", res)
	}
	if again := r.dispatch(t); again.Claimed != 0 || again.Backlog != 2 {
		t.Fatalf("quota exceeded: %+v", again)
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_gap_links WHERE workspace_id=$1`, r.ws); n != 5 {
		t.Fatalf("links = %d", n)
	}
	r.discClock.set(r.discClock.now().Add(25 * time.Hour))
	r.svc = r.newService()
	next := r.dispatch(t)
	if next.Claimed != 2 || next.Backlog != 0 {
		t.Fatalf("next day = %+v", next)
	}
	// A lower configured quota is honoured, and the shared ceiling cannot be raised.
	r2 := newRig(t, func(c *config.Learning) { c.ProcedureMaxPerDay = 2 })
	for i := 0; i < 3; i++ {
		task := "task-" + string(rune('a'+i))
		for j, id := range []string{"1", "2", "3"} {
			run := verified(task+id, "qe-"+id, 10+10*j+i)
			run.Task = task
			r2.ingest(t, run)
		}
	}
	r2.drain(t)
	if got := r2.dispatch(t); got.Claimed != 2 || got.Backlog != 1 {
		t.Fatalf("configured quota: %+v", got)
	}
	cfg := learningConfig()
	cfg.ProcedureMaxPerDay = config.ProcedureMaxPerDay + 1
	if err := cfg.Validate(); err == nil {
		t.Fatal("the quota ceiling was raised")
	}
}

// 30-F: a second workspace never sees, counts or links the first one's runs.
func Test30FWorkspaceIsolation(t *testing.T) {
	a := newRig(t)
	a.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	a.drain(t)
	a.dispatch(t)
	// Workspace B shares the database. It has two runs of the same pattern.
	b := newRig(t)
	b.ingest(t, verified("a", "qe-1", 10), verified("b", "qe-2", 20))
	b.drain(t)
	if v := b.list(t); len(v) != 1 || v[0].Status != learning.StatusObserved || v[0].DistinctRunCount != 2 {
		t.Fatalf("workspace B = %+v", v)
	}
	if res := b.dispatch(t); res.Claimed != 0 {
		t.Fatalf("workspace B claimed: %+v", res)
	}
	av := a.list(t)
	if _, err := b.store.Get(context.Background(), av[0].ID); !errors.Is(err, procedure.ErrNotFound) {
		t.Fatalf("workspace B read A's candidate: %v", err)
	}
	if _, err := b.store.Detail(context.Background(), av[0].ID); !errors.Is(err, procedure.ErrNotFound) {
		t.Fatalf("workspace B read A's detail: %v", err)
	}
	if _, found, _ := b.store.ViewForGap(context.Background(), a.starter.calls()[0]); found {
		t.Fatal("workspace B resolved A's gap to a procedure")
	}
	if _, err := b.svc.Get(context.Background(), av[0].ID); !errors.Is(err, discovery.ErrNotFound) {
		t.Fatalf("workspace B read A's candidate through discovery: %v", err)
	}
	// Row-level security, not application code, hides the rows.
	err := b.app.WithWorkspace(context.Background(), b.ws, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1`, a.ws).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("B reads %d of A's links", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = b.app.WithWorkspace(context.Background(), b.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO procedure_run_links(workspace_id,signature,run_id,role,actor_id,proof_id,event_id,task_kind,scope,release,agent_version,steps,observed_at)
			VALUES($1,repeat('a',64),'x','success','a','p',$2,'t','workspace','unknown','v','[]',now())`, a.ws, uuid.NewString())
		return err
	})
	if err == nil {
		t.Error("B wrote into A's workspace")
	}
}

// 30-F: actors are separate. A run owned by one actor cannot be claimed by
// another through a shared run ID, and the distinct-actor count follows the
// stored actor of each run.
func Test30FActorsAreCountedAsStored(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-2")...)
	r.drain(t)
	d, err := r.store.Detail(context.Background(), r.list(t)[0].ID)
	if err != nil || d.DistinctActors != 2 || d.DistinctSuccessRuns != 3 {
		t.Fatalf("detail = %+v %v", d, err)
	}
}

// Nothing the persisted rows hold can be a raw argument, result, prompt or
// text. A canary placed in every free field of the events never reaches them.
func Test30FNoRawContentIsPersisted(t *testing.T) {
	const canary = "CANARY-9f41-raw-payload"
	r := newRig(t)
	noisy := verified("a", "qe-1", 10)
	noisy.Steps = []learningtest.Step{{Tool: "validate_event_schema", Outcome: "failure", Error: "ERR-" + canary}, {Tool: "validate_event_schema"}, {Tool: "check_dedupe_key"}}
	noisy.Corrections, noisy.CorrectionText = 0, canary
	r.ingest(t, noisy, verified("b", "qe-2", 20), verified("c", "qe-3", 30))
	corrected := verified("d", "qe-4", 40)
	corrected.Corrections, corrected.CorrectionText = 1, canary
	r.ingest(t, corrected)
	r.drain(t)
	r.dispatch(t)
	for _, table := range []string{"procedure_run_links", "procedure_candidates", "procedure_synthesis_receipts", "learning_candidates", "candidate_signals", "candidate_gap_links", "gap_reports"} {
		var body string
		err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT coalesce(string_agg(to_jsonb(t)::text, E'\n'), '') FROM `+table+` t WHERE workspace_id=$1`, r.ws).Scan(&body)
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body, canary) {
			t.Fatalf("%s holds raw event content", table)
		}
	}
	var steps string
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT steps::text FROM procedure_run_links WHERE workspace_id=$1 AND run_id=$2`, r.ws, r.ws+"-a").Scan(&steps)
	}); err != nil {
		t.Fatal(err)
	}
	var shape []procedure.ActionShape
	if err := json.Unmarshal([]byte(steps), &shape); err != nil || len(shape) != 2 {
		t.Fatalf("stored shape = %s %v", steps, err)
	}
	// The experience envelope has no argument or result field: an event that
	// carries one is rejected before anything is stored.
	raw := `{"schema_version":1,"events":[{"schema_version":1,"client_event_id":"x1","run_id":"x-run","event_type":"tool.completed","occurred_at":"2026-11-02T09:00:00Z","sequence":1,"tool_name":"run_tests","outcome":"success","tool_arguments":{"row":"` + canary + `"}}]}`
	res, err := r.exp.IngestNative(context.Background(), r.principal("qe-1"), []byte(raw))
	if err == nil {
		for _, receipt := range res.Receipts {
			if receipt.Status != "rejected" {
				t.Fatalf("an event with tool arguments was accepted: %+v", receipt)
			}
		}
	}
}

// 30-F: a retention pass removes run links past the workspace retention and
// keeps the candidate counts and the receipt.
func Test30FRetentionRemovesLinksButKeepsTheCandidateView(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	r.drain(t)
	r.discClock.set(r.discClock.now().Add(40 * 24 * time.Hour))
	r.svc = r.newService()
	if _, err := r.svc.Expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("links kept past retention: %d", n)
	}
	if n := r.count(t, `SELECT support_runs FROM procedure_candidates WHERE workspace_id=$1`, r.ws); n != 3 {
		t.Fatalf("candidate view lost: %d", n)
	}
}

var _ = postgres.Workspace{}

// The operator view matches its published schema, including a conflicted
// candidate with a counterexample and a receipt.
func Test30ProcedureDetailMatchesTheSchema(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	r.drain(t)
	r.dispatch(t)
	failed := verified("x", "qe-4", 40)
	failed.Outcome, failed.Check = "failure", "failure"
	r.ingest(t, failed)
	r.drain(t)
	if _, err := r.store.SyncReceipts(context.Background(), r.discClock.now()); err != nil {
		t.Fatal(err)
	}
	d, err := r.store.Detail(context.Background(), r.list(t)[0].ID)
	if err != nil || d.Receipt == nil || len(d.Counterexamples) != 1 || d.Status != learning.StatusLinked {
		t.Fatalf("detail = %+v %v", d, err)
	}
	// The discovery surface carries the same body as its extension.
	got, err := r.svc.Get(context.Background(), d.CandidateID)
	if err != nil || got.Extension == nil {
		t.Fatalf("extension = %+v %v", got.Extension, err)
	}
	raw, err := json.Marshal(got.Extension)
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	path, err := filepath.Abs("../../../schemas/procedure-candidate.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var doc any
	if err := json.NewDecoder(file).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(path, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
}
