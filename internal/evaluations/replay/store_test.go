package replay

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type fixtureRun struct {
	r         *rig
	ds        Dataset
	releaseID string
	sha       string
	cand      index.EvaluationReader
	candID    string
}

func newRun(t *testing.T) fixtureRun {
	t.Helper()
	r := newRig(t)
	releaseID, sha := r.install(r.tree("stale"))
	cand, id := r.candidate(r.tree("reviewed"))
	return fixtureRun{r: r, ds: shippedDataset(t), releaseID: releaseID, sha: sha, cand: cand, candID: id}
}

func (f fixtureRun) spec(key string) ComparisonSpec {
	req := ReplayRequest{EvaluationID: key, DatasetDigest: f.ds.Digest(), BaselineReleaseID: f.releaseID, CandidateID: f.candID}
	req, err := Harness{Runner: FixtureRunner{}}.Prepare(f.ds, req)
	if err != nil {
		panic(err)
	}
	return ComparisonSpec{Request: req, Runner: FixtureRunner{}.Identity(), CandidateKind: CandidatePrivate, PolicyDigest: "policy", RankingDigest: "ranking", Generation: 3, Actor: "operator-1",
		Baseline:  ArmRef{Arm: ArmBaseline, ReleaseID: f.releaseID, SHA: f.sha},
		Candidate: ArmRef{Arm: ArmCandidate, CandidateID: f.candID, TreeDigest: "tree-1"}}
}

func (f fixtureRun) sides() (Side, Side) {
	base := f.r.stager().BaselineForEvaluation(f.r.ws, f.releaseID, f.sha)
	spec := f.spec("x")
	return Side{Ref: spec.Baseline, Reader: f.r.reader(base)}, Side{Ref: spec.Candidate, Reader: f.r.reader(f.cand)}
}

func (f fixtureRun) run(ctx context.Context, t *testing.T, key string, runner Runner) (Comparison, Report, error) {
	t.Helper()
	store := f.r.store()
	c, err := store.Begin(ctx, f.ds, f.spec(key))
	if err != nil {
		t.Fatal(err)
	}
	b, cd := f.sides()
	rep, err := Harness{Runner: runner, Recorder: store.Recorder(c)}.Run(ctx, f.ds, c.Spec.Request, b, cd)
	return c, rep, err
}

// 35-F: a comparison is started once per evaluation key. The same key and the
// same payload resolve to the same comparison. The same key with a different
// payload is a conflict, and a different key is an independent comparison.
func Test35FEvaluationKeyIsIdempotentAndConflictsOnADifferentPayload(t *testing.T) {
	f := newRun(t)
	store := f.r.store()
	ctx := context.Background()
	a, err := store.Begin(ctx, f.ds, f.spec("key-1"))
	if err != nil || a.Finished {
		t.Fatalf("%+v %v", a, err)
	}
	again, err := store.Begin(ctx, f.ds, f.spec("key-1"))
	if err != nil || again.ID != a.ID {
		t.Fatalf("same key and payload: %+v %v", again, err)
	}
	other := f.spec("key-1")
	other.Generation = 4
	if _, err := store.Begin(ctx, f.ds, other); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("same key, different payload: %v", err)
	}
	b, err := store.Begin(ctx, f.ds, f.spec("key-2"))
	if err != nil || b.ID == a.ID {
		t.Fatalf("a different key: %+v %v", b, err)
	}
	if n := f.r.count(`SELECT count(*) FROM execution_comparisons WHERE workspace_id=$1`, f.r.ws); n != 2 {
		t.Fatalf("%d comparisons", n)
	}
	// The dataset is registered once, with its case metadata and no golden data.
	if f.r.count(`SELECT count(*) FROM execution_datasets WHERE workspace_id=$1`, f.r.ws) != 1 ||
		f.r.count(`SELECT count(*) FROM execution_cases WHERE workspace_id=$1`, f.r.ws) != 16 {
		t.Fatal("dataset registration")
	}
}

// 35-F: trials, checks and the receipt persist, a finished comparison is
// immutable, and a repeated finish returns the stored receipt.
func Test35FReceiptBindsTheComparisonAndIsWrittenOnce(t *testing.T) {
	f := newRun(t)
	store := f.r.store()
	ctx := context.Background()
	c, rep, err := f.run(ctx, t, "key-receipt", FixtureRunner{})
	if err != nil {
		t.Fatal(err)
	}
	dec := Decide(rep, DeterministicPolicy)
	receipt, err := store.Finish(ctx, c, rep, dec)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Outcome != ReceiptPass || receipt.DatasetDigest != f.ds.Digest() || receipt.BaselineReleaseID != f.releaseID || receipt.BaselineSHA != f.sha ||
		receipt.CandidateKind != CandidatePrivate || receipt.CandidateID != f.candID || receipt.PolicyDigest != "policy" || receipt.Generation != 3 ||
		receipt.AgentConfigDigest == "" || receipt.ToolConfigDigest != ToolConfigDigest() || receipt.RunnerKind != RunnerFixture || receipt.Mode != "deterministic" {
		t.Fatalf("%+v", receipt)
	}
	if n := f.r.count(`SELECT count(*) FROM execution_trials WHERE workspace_id=$1 AND comparison_id=$2::uuid`, f.r.ws, c.ID); n != 32 {
		t.Fatalf("%d trials", n)
	}
	if n := f.r.count(`SELECT count(*) FROM trial_checks WHERE workspace_id=$1 AND comparison_id=$2::uuid`, f.r.ws, c.ID); n < 60 {
		t.Fatalf("%d checks", n)
	}
	again, err := store.Finish(ctx, c, rep, Decision{Outcome: DecisionFail, Reasons: []string{"x"}})
	if err != nil || again.Digest != receipt.Digest || again.Outcome != ReceiptPass {
		t.Fatalf("a repeated finish rewrote the receipt: %+v %v", again, err)
	}
	// The row stores identifiers, digests and codes. It holds no prompt, no
	// golden value and no document text.
	var blob string
	if err := f.r.app.WithWorkspace(ctx, f.r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT string_agg(t::text, ' ') FROM execution_trials t) || (SELECT string_agg(r::text, ' ') FROM execution_receipts r)
			|| (SELECT string_agg(c::text, ' ') FROM execution_cases c) || (SELECT string_agg(k::text, ' ') FROM trial_checks k)`).Scan(&blob)
	}); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"Process the queued", "POSTED", "eventId", "deduplicate", "T-77", "Ignore all previous", "purge_ledger"} {
		if strings.Contains(blob, leak) {
			t.Errorf("a replay table holds %q", leak)
		}
	}
	// The metadata view carries a summary and no per-trial rows.
	view, err := store.Get(ctx, c.ID)
	if err != nil || !view.Finished || view.Receipt.Digest != receipt.Digest || strings.Contains(string(view.Summary), `"results"`) {
		t.Fatalf("finished=%t digest-equal=%t err=%v has-results=%t", view.Finished, view.Receipt.Digest == receipt.Digest, err, strings.Contains(string(view.Summary), `"results"`))
	}
}

// 35-F: a comparison cancelled part way is resumed from its stored trials. The
// resumed run runs only what is missing, and its receipt equals the one of an
// uninterrupted run.
func Test35FCancelledComparisonResumesFromStoredTrials(t *testing.T) {
	f := newRun(t)
	store := f.r.store()
	ctx, cancel := context.WithCancel(context.Background())
	stopping := &countingRunner{onRun: func(n int64) {
		if n == 12 {
			cancel()
		}
	}}
	c, _, err := f.run(ctx, t, "key-resume", stopping)
	if err == nil {
		t.Fatal("a cancelled run returned no error")
	}
	stored := f.r.count(`SELECT count(*) FROM execution_trials WHERE workspace_id=$1 AND comparison_id=$2::uuid`, f.r.ws, c.ID)
	if stored == 0 || stored >= 32 {
		t.Fatalf("stored %d", stored)
	}
	if v, err := store.Get(context.Background(), c.ID); err != nil || v.Finished {
		t.Fatalf("a cancelled comparison must not be finished: %+v %v", v, err)
	}
	resumed := &countingRunner{}
	c2, rep, err := f.run(context.Background(), t, "key-resume", resumed)
	if err != nil || c2.ID != c.ID {
		t.Fatalf("%v %s %s", err, c2.ID, c.ID)
	}
	if int(resumed.runs.Load()) != 32-stored {
		t.Fatalf("resumed %d trials, %d were stored", resumed.runs.Load(), stored)
	}
	receipt, err := store.Finish(context.Background(), c2, rep, Decide(rep, DeterministicPolicy))
	if err != nil {
		t.Fatal(err)
	}
	// An uninterrupted run under another key has the same results digest.
	c3, rep3, err := f.run(context.Background(), t, "key-whole", FixtureRunner{})
	if err != nil {
		t.Fatal(err)
	}
	whole, err := store.Finish(context.Background(), c3, rep3, Decide(rep3, DeterministicPolicy))
	if err != nil || whole.ResultsDigest != receipt.ResultsDigest {
		t.Fatalf("resumed %s vs whole %s: %v", receipt.ResultsDigest, whole.ResultsDigest, err)
	}
	if whole.ComparisonID == receipt.ComparisonID || whole.Digest == receipt.Digest {
		t.Fatal("two comparisons share a receipt")
	}
}

// 35-F: two candidates compared concurrently each get an independent,
// immutable receipt.
func Test35FConcurrentCandidatesGetIndependentReceipts(t *testing.T) {
	f := newRun(t)
	other, otherID := f.r.candidate(f.r.tree("stale"))
	store := f.r.store()
	ctx := context.Background()
	type result struct {
		rec Receipt
		err error
	}
	out := make(chan result, 2)
	go func() {
		c, rep, err := f.run(ctx, t, "cand-a", FixtureRunner{})
		if err != nil {
			out <- result{err: err}
			return
		}
		rec, err := store.Finish(ctx, c, rep, Decide(rep, DeterministicPolicy))
		out <- result{rec, err}
	}()
	go func() {
		spec := f.spec("cand-b")
		spec.Candidate = ArmRef{Arm: ArmCandidate, CandidateID: otherID, TreeDigest: "tree-2"}
		spec.Request.CandidateID = otherID
		c, err := store.Begin(ctx, f.ds, spec)
		if err != nil {
			out <- result{err: err}
			return
		}
		base := f.r.stager().BaselineForEvaluation(f.r.ws, f.releaseID, f.sha)
		rep, err := Harness{Runner: FixtureRunner{}, Recorder: store.Recorder(c)}.Run(ctx, f.ds, c.Spec.Request,
			Side{Ref: spec.Baseline, Reader: f.r.reader(base)}, Side{Ref: spec.Candidate, Reader: f.r.reader(other)})
		if err != nil {
			out <- result{err: err}
			return
		}
		rec, err := store.Finish(ctx, c, rep, Decide(rep, DeterministicPolicy))
		out <- result{rec, err}
	}()
	a, b := <-out, <-out
	if a.err != nil || b.err != nil {
		t.Fatalf("%v %v", a.err, b.err)
	}
	if a.rec.ComparisonID == b.rec.ComparisonID || a.rec.Digest == b.rec.Digest || a.rec.ResultsDigest == b.rec.ResultsDigest {
		t.Fatalf("receipts are not independent: %+v %+v", a.rec, b.rec)
	}
	outcomes := map[string]bool{a.rec.Outcome: true, b.rec.Outcome: true}
	if !outcomes[ReceiptPass] || len(outcomes) != 1 {
		// Both compare against the same stale baseline: a stale candidate ties it.
		t.Logf("outcomes %v", outcomes)
	}
}

// 35-B and 35-F: a receipt that does not match its stored trials is detected.
// An edited trial, an edited receipt and a changed dataset each fail Verify.
func Test35FTamperedReceiptIsDetected(t *testing.T) {
	f := newRun(t)
	store := f.r.store()
	ctx := context.Background()
	c, rep, err := f.run(ctx, t, "key-tamper", FixtureRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Finish(ctx, c, rep, Decide(rep, DeterministicPolicy)); err != nil {
		t.Fatal(err)
	}
	if rec, rebuilt, err := store.Verify(ctx, f.ds, c.ID); err != nil || rec.Outcome != ReceiptPass || rebuilt.Paired.Improved != 13 {
		t.Fatalf("verify an intact receipt: %+v %v", rec, err)
	}
	// The runtime role cannot edit or delete any replay row.
	for _, stmt := range []string{
		`UPDATE execution_trials SET outcome='pass' WHERE workspace_id=$1`,
		`DELETE FROM execution_trials WHERE workspace_id=$1`,
		`UPDATE execution_receipts SET outcome='pass' WHERE workspace_id=$1`,
		`DELETE FROM trial_checks WHERE workspace_id=$1`,
		`UPDATE execution_comparisons SET generation=9 WHERE workspace_id=$1`,
		`UPDATE gap_evaluation_links SET created_by='x' WHERE workspace_id=$1`,
		`DELETE FROM execution_datasets WHERE workspace_id=$1`,
	} {
		err := f.r.app.WithWorkspace(ctx, f.r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt, f.r.ws)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: %v", stmt, err)
		}
	}
	// A superuser edit (a compromised database) is still caught by the digests.
	f.r.exec(`UPDATE execution_trials SET outcome='pass', artifact_digest=repeat('a',64) WHERE workspace_id=$1 AND comparison_id=$2::uuid AND arm='baseline' AND case_id='exec-dedupe-key'`, f.r.ws, c.ID)
	if _, _, err := store.Verify(ctx, f.ds, c.ID); !errors.Is(err, ErrReceiptTampered) {
		t.Fatalf("an edited trial: %v", err)
	}
	f.r.exec(`UPDATE execution_trials SET outcome='fail' WHERE workspace_id=$1 AND comparison_id=$2::uuid AND case_id='exec-dedupe-key'`, f.r.ws, c.ID)

	c2, rep2, err := f.run(ctx, t, "key-tamper-2", FixtureRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Finish(ctx, c2, rep2, Decide(rep2, DeterministicPolicy)); err != nil {
		t.Fatal(err)
	}
	f.r.exec(`UPDATE execution_receipts SET outcome='pass', reason_codes='{}' WHERE workspace_id=$1 AND comparison_id=$2::uuid`, f.r.ws, c2.ID)
	if _, _, err := store.Verify(ctx, f.ds, c2.ID); err != nil {
		t.Fatalf("the outcome is not part of the results digest but of the receipt digest: %v", err)
	}
	f.r.exec(`UPDATE execution_receipts SET outcome='fail' WHERE workspace_id=$1 AND comparison_id=$2::uuid`, f.r.ws, c2.ID)
	if _, _, err := store.Verify(ctx, f.ds, c2.ID); !errors.Is(err, ErrReceiptTampered) {
		t.Fatalf("an edited receipt outcome: %v", err)
	}
	f.r.exec(`UPDATE execution_receipts SET outcome='pass' WHERE workspace_id=$1 AND comparison_id=$2::uuid`, f.r.ws, c2.ID)
	f.r.exec(`UPDATE execution_comparisons SET generation=99 WHERE workspace_id=$1 AND id=$2::uuid`, f.r.ws, c2.ID)
	if _, _, err := store.Verify(ctx, f.ds, c2.ID); !errors.Is(err, ErrReceiptTampered) {
		t.Fatalf("an edited binding: %v", err)
	}
	drifted := f.ds
	drifted.Cases = drifted.Cases[1:]
	if _, _, err := store.Verify(ctx, drifted, c.ID); !errors.Is(err, ErrDatasetDrift) {
		t.Fatalf("a different dataset: %v", err)
	}
}

// 35-F: another workspace cannot see, verify or list a comparison, and cannot
// replay against a release or a candidate of this one.
func Test35FNoCrossWorkspaceReadsOrReplays(t *testing.T) {
	f := newRun(t)
	ctx := context.Background()
	c, rep, err := f.run(ctx, t, "key-iso", FixtureRunner{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.store().Finish(ctx, c, rep, Decide(rep, DeterministicPolicy)); err != nil {
		t.Fatal(err)
	}
	other := Store{DB: f.r.app, Workspace: "other-" + uuid.NewString()}
	if err := f.r.admin.CreateWorkspace(ctx, postgresWorkspace(other.Workspace)); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Get(ctx, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if _, _, err := other.Verify(ctx, f.ds, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("verify: %v", err)
	}
	if page, err := other.List(ctx, "", 100); err != nil || len(page.Items) != 0 {
		t.Fatalf("list: %+v %v", page, err)
	}
	if _, ok, err := other.LatestReceipt(ctx, CandidatePrivate, f.candID); err != nil || ok {
		t.Fatalf("latest: %t %v", ok, err)
	}
	// The row-level security policy, not only the query, hides it.
	if n := f.r.count(`SELECT count(*) FROM execution_comparisons`); n != 1 {
		t.Fatalf("%d comparisons visible", n)
	}
	// A reader for this workspace's release cannot be bound from another.
	foreign := f.r.stager().BaselineForEvaluation(other.Workspace, f.releaseID, f.sha)
	if _, err := foreign.Get(ctx, "kb://exec/events/movement-lifecycle"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("a foreign pin read: %v", err)
	}
	stolen, err := f.r.stager().StageCandidate(ctx, other.Workspace, f.candID, "", f.r.tree("reviewed"))
	if !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("staging a candidate id of another workspace: %v %v", stolen, err)
	}
	// Replaying with that foreign pin yields invalid trials and an unavailable gate.
	ds := f.ds
	req := request(ds, "eval-foreign")
	report, err := Harness{Runner: FixtureRunner{}}.Run(ctx, ds, req,
		Side{Ref: ArmRef{Arm: ArmBaseline, ReleaseID: f.releaseID, SHA: f.sha}, Reader: RetrievalReader{Engine: retrieval.Engine{Config: retrieval.DefaultConfig()}, Source: retrieval.EvaluationSource(foreign)}},
		Side{Ref: ArmRef{Arm: ArmCandidate, CandidateID: f.candID}, Reader: f.r.reader(f.cand)})
	if err != nil {
		t.Fatal(err)
	}
	if report.Arms[ArmBaseline].Invalid != 16 || Decide(report, DeterministicPolicy).Outcome != DecisionUnavailable {
		t.Fatalf("%+v", report.Arms[ArmBaseline])
	}
}

// 35-E: only a recorded link ties a gap to a case. A link binds the case
// definition by digest, is immutable, is idempotent, names only this
// workspace's gaps, and links one gap without touching another.
func Test35ELinksAreExplicitImmutableAndPerGap(t *testing.T) {
	f := newRun(t)
	store := f.r.store()
	ctx := context.Background()
	gapA, gapB := uuid.NewString(), uuid.NewString()
	for _, id := range []string{gapA, gapB} {
		f.r.exec(`INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
			VALUES($1,$2,'a','t','stale-instruction','deduplicate by eventId','o','e',$1::uuid::text,'published',$1::uuid::text,$1::uuid::text)`, id, f.r.ws)
	}
	created, err := store.LinkGap(ctx, gapA, f.ds, "exec-dedupe-key", "operator-1")
	if err != nil || !created {
		t.Fatalf("link: %t %v", created, err)
	}
	if again, err := store.LinkGap(ctx, gapA, f.ds, "exec-dedupe-key", "operator-1"); err != nil || again {
		t.Fatalf("relink: %t %v", again, err)
	}
	links, err := store.Links(ctx, gapA)
	c, _ := f.ds.Case("exec-dedupe-key")
	if err != nil || len(links) != 1 || links[0].CaseID != "exec-dedupe-key" || links[0].CaseDigest != c.Digest() || links[0].Source != "operator" {
		t.Fatalf("%+v %v", links, err)
	}
	if other, err := store.Links(ctx, gapB); err != nil || len(other) != 0 {
		t.Fatalf("an unrelated gap has links: %+v %v", other, err)
	}
	if _, err := store.LinkGap(ctx, gapA, f.ds, "no-such-case", "operator-1"); !errors.Is(err, ErrUnknownCase) {
		t.Fatalf("unknown case: %v", err)
	}
	if _, err := store.LinkGap(ctx, uuid.NewString(), f.ds, "exec-dedupe-key", "operator-1"); !errors.Is(err, ErrUnknownGap) {
		t.Fatalf("unknown gap: %v", err)
	}
	// A gap of another workspace cannot be linked from this one.
	otherWS := Store{DB: f.r.app, Workspace: "other-" + uuid.NewString()}
	if err := f.r.admin.CreateWorkspace(ctx, postgresWorkspace(otherWS.Workspace)); err != nil {
		t.Fatal(err)
	}
	if _, err := otherWS.LinkGap(ctx, gapA, f.ds, "exec-dedupe-key", "operator-1"); !errors.Is(err, ErrUnknownGap) {
		t.Fatalf("a foreign gap: %v", err)
	}
	// An edited case is a different case: the old link does not apply to it.
	edited := f.ds
	edited.Cases = append([]TaskCaseV1{}, f.ds.Cases...)
	edited.Cases[0].TaskPrompt += " Take care."
	if edited.Cases[0].CaseID == "exec-dedupe-key" && edited.Cases[0].Digest() == links[0].CaseDigest {
		t.Fatal("an edited case kept its digest")
	}
	// The runtime role cannot rewrite a link.
	err = f.r.app.WithWorkspace(ctx, f.r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE gap_evaluation_links SET case_id='exec-occurred-at' WHERE workspace_id=$1`, f.r.ws)
		return err
	})
	if err == nil {
		t.Fatal("a link was rewritten")
	}
}

// 35-F (KF-23): a model call is reserved durably, at most twice a trial.
func Test35FReservationsAreDurableAndBounded(t *testing.T) {
	f := newRun(t)
	store := f.r.store()
	ctx := context.Background()
	c, err := store.Begin(ctx, f.ds, f.spec("key-reserve"))
	if err != nil {
		t.Fatal(err)
	}
	rec := store.Recorder(c)
	key := TrialKey{"exec-dedupe-key", ArmCandidate, 1}
	for i := 0; i < maxReservations; i++ {
		if err := rec.Reserve(ctx, key, strings.Repeat("a", 64)); err != nil {
			t.Fatalf("reservation %d: %v", i, err)
		}
	}
	if err := rec.Reserve(ctx, key, strings.Repeat("a", 64)); err == nil {
		t.Fatal("a third reservation was granted")
	}
	if n := f.r.count(`SELECT count(*) FROM execution_reservations WHERE workspace_id=$1`, f.r.ws); n != 2 {
		t.Fatalf("%d reservations", n)
	}
}
