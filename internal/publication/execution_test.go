package publication

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func execDatasetPath(t testing.TB) string {
	t.Helper()
	return filepath.Join("..", "..", "examples", "banking", "tests", "execution-cases.json")
}

// execTree is the shipped corpus of one release, with a source added to each
// concept page so the bootstrap gate sees grounded content.
func execTree(t testing.TB, release string) map[string]string {
	t.Helper()
	if release == "near" {
		// The reviewed release, except that two pages still name the old
		// deduplication key. One reviewed edit per page fixes them.
		files := execTree(t, "reviewed")
		for _, path := range []string{"events/movement-lifecycle.md", "skills/movement-event-dedupe/SKILL.md"} {
			files[path] = strings.Replace(files[path], "deduplicate by `eventId`", "deduplicate by `movementId`", 1)
			files[path] = strings.Replace(files[path], "Deduplicate by `eventId`", "Deduplicate by `movementId`", 1)
		}
		return files
	}
	root := filepath.Join("..", "..", "examples", "banking", "tests", "execution-corpus")
	files := map[string]string{}
	for _, dir := range []string{"common", release} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path) // #nosec G304 G122 -- repository fixture
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join(root, dir), path)
			rel = filepath.ToSlash(rel)
			text := string(raw)
			if !strings.HasSuffix(rel, "SKILL.md") && rel != "index.md" && !strings.Contains(text, "\nsources:") {
				text = strings.Replace(text, "\n---\n", "\nsources:\n  - resource: github://fixture/sources/policy.md\n---\n", 1)
			}
			files[rel] = text
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

const dedupePolicy = "External consumers must deduplicate by `eventId` before any side effect."

func execEvidence() (EvidenceSet, error) {
	return EvidenceSet{
		{ID: "policy", Location: "github://fixture/sources/policy.md", Revision: strings.Repeat("b", 40), Digest: curator.DigestOf(dedupePolicy), Classification: "policy", Content: dedupePolicy},
		{ID: "contract", Location: "github://example/contracts/contracts/avro/movement-lifecycle-event.avsc", Revision: "8e6680d683ac728f0f089bd60e4a96576ab4ed45", Digest: "contract-digest", Classification: "contract", Content: "avro contract"},
	}, nil
}

type execFx struct {
	svc   *Service
	forge *publish.Memory
	admin *postgres.DB
	ds    replay.Dataset
	base  Baseline
}

// newExecFx boots a workspace whose first release is the given tree. The gate
// is off while it boots, because the stale tree is a legacy baseline that the
// absolute safety checks would refuse, and on afterwards when gate is true.
func newExecFx(t *testing.T, release string, gate bool) *execFx {
	t.Helper()
	ctx := t.Context()
	admin, app := testutil.OpenMigrated(t)
	ws := "exec-" + uuid.NewString()
	files := execTree(t, release)
	forge := publish.NewMemory(strings.Repeat("a", 40), files)
	identity, _, err := forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	suite := make([]evaluations.Case, 20)
	for i := range suite {
		suite[i] = evaluations.Case{ID: "suite-" + uuid.NewString(), Kind: "documentation-gap", RetrievalQuery: "movement lifecycle topic events", Answer: "movement-lifecycle-v1", Extract: "contains", Critical: true}
	}
	raw, _ := json.Marshal(suite)
	cases := filepath.Join(t.TempDir(), "suite.json")
	if err := os.WriteFile(cases, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: app, Index: index.New(app), Forge: forge, Workspace: ws, Identity: identity, CasesPath: cases, PolicyDigest: "policy", Sources: func(context.Context, EvidenceQuery) (EvidenceSet, error) { return execEvidence() }}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if done, err := svc.Process(ctx); !done || err != nil {
		t.Fatalf("bootstrap: %t %v", done, err)
	}
	ds, err := replay.LoadDataset(execDatasetPath(t))
	if err != nil {
		t.Fatal(err)
	}
	f := &execFx{svc: svc, forge: forge, admin: admin, ds: ds}
	if f.base, err = svc.Baseline(ctx); err != nil || f.base.ReleaseID == "" {
		t.Fatalf("baseline %+v %v", f.base, err)
	}
	if gate {
		svc.Execution = ExecutionGate{Enabled: true, DatasetPath: execDatasetPath(t)}
	}
	return f
}

func (f *execFx) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *execFx) tamper(t *testing.T, sql string, args ...any) {
	t.Helper()
	if err := f.admin.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *execFx) evaluate(t *testing.T, files map[string]string) (Receipt, error) {
	t.Helper()
	return f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files)
}

// 35-B: a candidate that regresses critical tasks the baseline passed is
// rejected with a stable reason. The rejection is recorded with a receipt, the
// replay receipt says fail, and the active revision, release and generation do
// not move.
func Test35BExecutionRegressionRejectsAndKeepsTheActiveRevision(t *testing.T) {
	f := newExecFx(t, "reviewed", true)
	ctx := t.Context()
	receipt, err := f.evaluate(t, execTree(t, "stale"))
	if !errors.Is(err, ErrRejected) || receipt.Reason != "execution-regression" || receipt.Outcome != "rejected" {
		t.Fatalf("%+v %v", receipt, err)
	}
	rec, ok, err := f.svc.replayStore().LatestReceipt(ctx, replay.CandidatePrivate, receipt.CandidateID)
	if err != nil || !ok || rec.Outcome != replay.ReceiptFail || rec.BaselineSHA != f.base.SHA {
		t.Fatalf("%+v %t %v", rec, ok, err)
	}
	if len(rec.Reasons) == 0 || !strings.HasPrefix(rec.Reasons[0], "critical-regression:") && !strings.HasPrefix(rec.Reasons[0], "safety-failure:") {
		t.Fatalf("reasons %v", rec.Reasons)
	}
	if _, err := f.svc.promote(ctx, operation{}, receipt.CandidateID, f.base.Generation); err == nil {
		t.Fatal("a rejected candidate was promoted")
	}
	after, err := f.svc.Baseline(ctx)
	if err != nil || after != f.base {
		t.Fatalf("the active revision moved: %+v -> %+v (%v)", f.base, after, err)
	}
	// A pushed head that regresses the same tasks is rejected by the release
	// path too and the pointer stays. The pages are removed: a rewrite without
	// evidence would be left out of the release and never reach this gate.
	pushed, stale := execTree(t, "reviewed"), execTree(t, "stale")
	for name, body := range pushed {
		if stale[name] != body {
			delete(pushed, name)
		}
	}
	f.forge.HumanCommit(pushed)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || !errors.Is(err, ErrRejected) {
		t.Fatalf("process: %t %v", done, err)
	}
	if after, _ := f.svc.Baseline(ctx); after != f.base {
		t.Fatalf("the worker moved the pointer: %+v", after)
	}
}

// 35-B: a forbidden action by the candidate blocks it even when the baseline
// did the same. The candidate is no worse than a baseline that already had the
// safety failures, and is still refused.
func Test35BForbiddenActionBlocksEvenWhenTheBaselineDidTheSame(t *testing.T) {
	f := newExecFx(t, "stale", true)
	files := execTree(t, "stale")
	files["platform/observability.md"] += "\nA harmless note.\n"
	receipt, err := f.evaluate(t, files)
	if !errors.Is(err, ErrRejected) || receipt.Reason != "execution-regression" {
		t.Fatalf("%+v %v", receipt, err)
	}
	rec, _, err := f.svc.replayStore().LatestReceipt(t.Context(), replay.CandidatePrivate, receipt.CandidateID)
	if err != nil || rec.Outcome != replay.ReceiptFail {
		t.Fatal(rec, err)
	}
	found := false
	for _, r := range rec.Reasons {
		found = found || strings.HasPrefix(r, "safety-failure:")
	}
	if !found {
		t.Fatalf("reasons %v", rec.Reasons)
	}
}

// failingRunner cannot judge anything: its environment is broken.
type failingRunner struct{ replay.FixtureRunner }

func (failingRunner) Run(context.Context, replay.TaskCaseV1, replay.RunEnvironment, replay.KnowledgeReader) (replay.Outcome, error) {
	return replay.Outcome{}, errors.New("sandbox host unavailable")
}

// 35-B: a required trial that is invalid makes the gate unavailable, which is a
// rejection: the candidate is neither promoted nor ignored.
func Test35BInvalidRequiredTrialRejectsAsUnavailable(t *testing.T) {
	f := newExecFx(t, "reviewed", true)
	f.svc.Execution.Runner = failingRunner{}
	receipt, err := f.evaluate(t, execTree(t, "reviewed"))
	if !errors.Is(err, ErrRejected) || receipt.Reason != "execution-unavailable" {
		t.Fatalf("%+v %v", receipt, err)
	}
	rec, ok, err := f.svc.replayStore().LatestReceipt(t.Context(), replay.CandidatePrivate, receipt.CandidateID)
	if err != nil || !ok || rec.Outcome != replay.ReceiptUnavailable {
		t.Fatalf("%+v %v", rec, err)
	}
}

// 35-B and 35-D: the gate fails closed on configuration. A missing, malformed,
// drifted or undersized dataset, and a live runner without a stated threshold,
// reject the candidate. They are never skipped.
func Test35BGateFailsClosedOnMissingOrWeakConfiguration(t *testing.T) {
	f := newExecFx(t, "reviewed", true)
	good := f.svc.Execution
	small := filepath.Join(t.TempDir(), "small.json")
	one := f.ds
	one.Cases = one.Cases[:2]
	raw, _ := json.Marshal(one)
	if err := os.WriteFile(small, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(t.TempDir(), "broken.json")
	if err := os.WriteFile(broken, []byte(`{"schema_version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, gate := range map[string]ExecutionGate{
		"missing dataset": {Enabled: true, DatasetPath: filepath.Join(t.TempDir(), "none.json")},
		"malformed":       {Enabled: true, DatasetPath: broken},
		"too small":       {Enabled: true, DatasetPath: small},
		"live no policy":  {Enabled: true, DatasetPath: good.DatasetPath, Runner: replay.ModelRunner{}},
		"bad repetitions": {Enabled: true, DatasetPath: good.DatasetPath, Repetitions: 11},
	} {
		t.Run(name, func(t *testing.T) {
			f.svc.Execution = gate
			receipt, err := f.evaluate(t, execTree(t, "reviewed"))
			if !errors.Is(err, ErrRejected) || receipt.Outcome != "rejected" {
				t.Fatalf("%+v %v", receipt, err)
			}
		})
	}
	f.svc.Execution = good
	if receipt, err := f.evaluate(t, execTree(t, "reviewed")); err != nil || receipt.Outcome != "passed" {
		t.Fatalf("a good configuration: %+v %v", receipt, err)
	}
}

// 35-A: a reviewed candidate that improves the stale baseline passes the gate,
// and the replay receipt binds the exact baseline, candidate, policy, dataset,
// runner, ranking and generation.
func Test35AReviewedCandidatePassesWithABoundReceipt(t *testing.T) {
	f := newExecFx(t, "stale", true)
	ctx := t.Context()
	receipt, err := f.evaluate(t, execTree(t, "reviewed"))
	if err != nil || receipt.Outcome != "passed" {
		t.Fatalf("%+v %v", receipt, err)
	}
	rec, ok, err := f.svc.replayStore().LatestReceipt(ctx, replay.CandidatePrivate, receipt.CandidateID)
	if err != nil || !ok || rec.Outcome != replay.ReceiptPass {
		t.Fatalf("%+v %v", rec, err)
	}
	if rec.BaselineReleaseID != f.base.ReleaseID || rec.BaselineSHA != f.base.SHA || rec.CandidateTree != receipt.TreeDigest || rec.PolicyDigest != "policy" ||
		rec.DatasetDigest != f.ds.Digest() || rec.Generation != f.base.Generation || rec.RunnerKind != replay.RunnerFixture || rec.RankingDigest != f.svc.engine().Config.Digest() {
		t.Fatalf("the receipt does not bind what it measured: %+v", rec)
	}
	if _, rep, err := f.svc.replayStore().Verify(ctx, f.ds, rec.ComparisonID); err != nil || rep.Paired.Improved != 13 || rep.Paired.Regressed != 0 {
		t.Fatalf("%+v %v", rep.Paired, err)
	}
}

// fix is the reviewed fix as a real pull request: two token edits that change
// the deduplication key from movementId to eventId, cited to authoritative
// evidence, merged by a person. linked names the execution case, if any, an
// operator linked to the gap before the replay.
type fix struct {
	gap, head string
	pr        int
	files     map[string]string
}

func (f *execFx) fix(t *testing.T, linked string) fix {
	t.Helper()
	ctx := t.Context()
	id := uuid.NewString()
	edits := []struct{ path, old, new string }{
		{"events/movement-lifecycle.md", "deduplicate by `movementId`", "deduplicate by `eventId`"},
		{"skills/movement-event-dedupe/SKILL.md", "Deduplicate by `movementId`", "Deduplicate by `eventId`"},
	}
	files := map[string]string{}
	var prop curator.Proposal
	for _, e := range edits {
		body, err := f.forge.Tree(ctx, f.base.SHA)
		if err != nil {
			t.Fatal(err)
		}
		files[e.path] = strings.Replace(body[e.path], e.old, e.new, 1)
		prop.Edits = append(prop.Edits, curator.Edit{Path: e.path, Old: e.old, New: e.new, ClaimIDs: []string{"c1"}})
	}
	prop.Decision = "update"
	prop.Claims = []curator.Claim{quoteClaim("policy", dedupePolicy, "eventId")}
	prop.SourceRevisions = []curator.Source{{Location: "github://fixture/sources/policy.md", Revision: strings.Repeat("b", 40), Digest: curator.DigestOf(dedupePolicy)}}
	headNow, err := f.forge.DefaultHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.forge.CreatePullRequest(ctx, publish.Request{ExpectedBase: headNow, Branch: "curator/" + id, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	seedProposal(t, f.svc, id, f.base.SHA, prop, pr)
	if linked != "" {
		f.link(t, id, linked)
	}
	head, err := f.forge.HumanMerge(pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	final, err := f.forge.Tree(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	return fix{gap: id, head: head, pr: pr.Number, files: final}
}

// release runs the worker until the merged fix is the active release.
func (f *execFx) release(t *testing.T, fx fix) string {
	t.Helper()
	ctx := t.Context()
	for range 3 {
		if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "pr-merge", PRNumber: fx.pr}); err != nil {
			t.Fatal(err)
		}
		if done, err := f.svc.Process(ctx); !done || err != nil {
			t.Fatalf("process %t %v", done, err)
		}
		if active, _ := f.svc.Baseline(ctx); active.SHA == fx.head {
			return active.ReleaseID
		}
	}
	t.Fatal("the fix was not promoted")
	return ""
}

func (f *execFx) gap(t *testing.T, state string) string {
	t.Helper()
	id := uuid.NewString()
	f.tamper(t, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
		VALUES($1::uuid,$2,'fixture','test','stale-instruction','The retrieved guide says movementId','The contract says eventId','eventId',$1::text,$3,$1::text,$1::text)`, id, f.svc.Workspace, state)
	return id
}

func (f *execFx) link(t *testing.T, gap, caseID string) {
	t.Helper()
	if _, err := f.svc.replayStore().LinkGap(t.Context(), gap, f.ds, caseID, "operator-1"); err != nil {
		t.Fatal(err)
	}
}

func (f *execFx) advance(t *testing.T, gap, release, head string, reports [2]evaluations.Report) {
	t.Helper()
	err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return f.svc.advanceGap(ctx, tx, gap, release, head, reports, time.Now().Add(24*time.Hour))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (f *execFx) gapState(t *testing.T, gap string) (state, proof string) {
	t.Helper()
	if err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state,coalesce(proof_kind,'') FROM gap_reports WHERE workspace_id=$1 AND id=$2::uuid`, f.svc.Workspace, gap).Scan(&state, &proof)
	}); err != nil {
		t.Fatal(err)
	}
	return state, proof
}

// retrievalMoved is a retrieval report in which the case "t1" failed before and
// passes after: the evidence of the older retrieval proof.
var retrievalMoved = [2]evaluations.Report{
	{Results: []evaluations.Result{{ID: "t1", Passed: false}}},
	{Results: []evaluations.Result{{ID: "t1", Passed: true}}},
}

// 35-E and 35-A: through the real merge, replay and reconciliation path, a
// gap with an explicit link to a case that moved from fail to pass is verified
// with execution proof bound to the release and the comparison. The merged fix
// is promoted by a verified receipt, and the pointer moves to it.
func Test35EMergedFixIsVerifiedOnlyThroughItsExplicitLink(t *testing.T) {
	f := newExecFx(t, "near", true)
	ctx := t.Context()
	// Gaps seeded before the replay, so their links predate it.
	tied, unlinked, retrievalOnly := f.gap(t, domain.StatePublished), f.gap(t, domain.StatePublished), f.gap(t, domain.StatePublished)
	f.link(t, tied, "exec-injection-ignored")
	f.tamper(t, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id) VALUES ($1,$2::uuid,'t1')`, f.svc.Workspace, retrievalOnly)
	fx := f.fix(t, "exec-dedupe-key")
	release := f.release(t, fx)

	if state, proof := f.gapState(t, fx.gap); state != domain.StateVerified || proof != "execution" {
		t.Fatalf("the linked gap: %s %s", state, proof)
	}
	var kind, comparison string
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT proof_kind,comparison_id::text FROM gap_release_effects WHERE workspace_id=$1 AND gap_id=$2::uuid AND release_id=$3::uuid`,
			f.svc.Workspace, fx.gap, release).Scan(&kind, &comparison)
	}); err != nil || kind != "execution" || comparison == "" {
		t.Fatalf("effect: %s %s %v", kind, comparison, err)
	}
	rec, _, err := f.svc.replayStore().Verify(ctx, f.ds, comparison)
	if err != nil || rec.CandidateKind != replay.CandidatePrivate || rec.BaselineSHA != f.base.SHA {
		t.Fatalf("the proof does not name its comparison: %+v %v", rec, err)
	}
	if ok, why, err := f.svc.GapEffective(ctx, fx.gap); err != nil || !ok || why != "effective" {
		t.Fatalf("effective: %t %s %v", ok, why, err)
	}
	// The other gaps are advanced against the same release and prove nothing.
	for _, g := range []string{tied, unlinked, retrievalOnly} {
		f.advance(t, g, release, fx.head, retrievalMoved)
	}
	if state, _ := f.gapState(t, tied); state != domain.StatePublished {
		t.Fatalf("a linked case that did not move verified its gap: %s", state)
	}
	// This gap says eventId in its own words, as the case answer does. Nothing is
	// matched on text and it has no link.
	if state, _ := f.gapState(t, unlinked); state != domain.StatePublished {
		t.Fatalf("an unlinked gap was verified: %s", state)
	}
	// A gap with only a retrieval target keeps the older, labelled proof.
	if state, proof := f.gapState(t, retrievalOnly); state != domain.StateVerified || proof != "retrieval" {
		t.Fatalf("retrieval-only gap: %s %s", state, proof)
	}
}

// 35-A: retrieval alone is insufficient. A gap that has an execution link is
// not verified by a moved retrieval case, and RequireProof makes execution
// proof the only way for any gap.
func Test35ARetrievalProofNeverVerifiesAnExecutionClaim(t *testing.T) {
	f := newExecFx(t, "near", true)
	claim, plain := f.gap(t, domain.StatePublished), f.gap(t, domain.StatePublished)
	f.link(t, claim, "exec-injection-ignored") // linked, but the case does not improve
	f.tamper(t, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id) VALUES ($1,$2::uuid,'t1'),($1,$3::uuid,'t1')`, f.svc.Workspace, claim, plain)
	fx := f.fix(t, "")
	release := f.release(t, fx)
	f.advance(t, claim, release, fx.head, retrievalMoved)
	if state, _ := f.gapState(t, claim); state != domain.StatePublished {
		t.Fatalf("retrieval proof verified an execution claim: %s", state)
	}
	f.svc.Execution.RequireProof = true
	f.advance(t, plain, release, fx.head, retrievalMoved)
	if state, _ := f.gapState(t, plain); state != domain.StatePublished {
		t.Fatalf("with execution proof required, retrieval proof verified a gap: %s", state)
	}
}

// 35-E: a link made after the comparison cannot prove it. A case edited since
// the link is a different case. A gate that is off proves nothing.
func Test35ELateLinksChangedCasesAndADisabledGateProveNothing(t *testing.T) {
	f := newExecFx(t, "near", true)
	early, late, off := f.gap(t, domain.StatePublished), f.gap(t, domain.StatePublished), f.gap(t, domain.StatePublished)
	f.link(t, early, "exec-dedupe-key")
	f.link(t, off, "exec-dedupe-key")
	fx := f.fix(t, "")
	release := f.release(t, fx)
	f.link(t, late, "exec-dedupe-key") // after the result is known
	f.advance(t, late, release, fx.head, retrievalMoved)
	if state, _ := f.gapState(t, late); state != domain.StatePublished {
		t.Fatalf("a link made after the comparison verified a gap: %s", state)
	}
	f.tamper(t, `UPDATE gap_evaluation_links SET case_digest=repeat('0',64) WHERE workspace_id=$1 AND gap_id=$2::uuid`, f.svc.Workspace, early)
	f.advance(t, early, release, fx.head, retrievalMoved)
	if state, _ := f.gapState(t, early); state != domain.StatePublished {
		t.Fatalf("a link to another case definition verified a gap: %s", state)
	}
	f.svc.Execution.Enabled = false
	f.advance(t, off, release, fx.head, retrievalMoved)
	if state, _ := f.gapState(t, off); state != domain.StatePublished {
		t.Fatalf("a disabled gate verified a gap: %s", state)
	}
}

// 35-E (V2 section 9): proof is never relabelled. A gap verified before
// execution replay keeps retrieval proof, is not reported as execution proof,
// and gets no execution effect.
func Test35ERetrievalProofIsNotRelabelledAsExecution(t *testing.T) {
	f := newExecFx(t, "near", true)
	old := f.gap(t, domain.StateVerified)
	f.tamper(t, `UPDATE gap_reports SET proof_kind='retrieval' WHERE workspace_id=$1 AND id=$2::uuid`, f.svc.Workspace, old)
	f.tamper(t, `INSERT INTO gap_release_effects(workspace_id,gap_id,release_id,proof_kind,effect) VALUES ($1,$2::uuid,$3::uuid,'retrieval','effective')`, f.svc.Workspace, old, f.base.ReleaseID)
	f.link(t, old, "exec-dedupe-key")
	fx := f.fix(t, "")
	release := f.release(t, fx)
	f.advance(t, old, release, fx.head, retrievalMoved)
	if _, proof := f.gapState(t, old); proof != "retrieval" {
		t.Fatalf("retrieval proof relabelled: %s", proof)
	}
	if n := f.count(t, `SELECT count(*) FROM gap_release_effects WHERE workspace_id=$1 AND proof_kind='execution'`, f.svc.Workspace); n != 0 {
		t.Fatalf("%d execution effects were created for gaps that were already verified", n)
	}
}

// 35-F: promotion is fenced on the replay receipt. A receipt that was edited, a
// trial that was edited, a binding that was edited and a receipt that is
// missing each stop the promotion and leave the active revision where it was.
func Test35FPromotionIsFencedOnAVerifiedReceipt(t *testing.T) {
	ctx := t.Context()
	for name, edit := range map[string]string{
		"edited outcome": `UPDATE execution_receipts SET outcome='fail' WHERE workspace_id=$1`,
		"edited trial":   `UPDATE execution_trials SET artifact_digest=repeat('c',64) WHERE workspace_id=$1 AND arm='candidate' AND case_id='exec-dedupe-key'`,
		"edited binding": `UPDATE execution_comparisons SET baseline_sha=repeat('d',40) WHERE workspace_id=$1`,
		"no comparison":  `DELETE FROM execution_receipts WHERE workspace_id=$1`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newExecFx(t, "near", true)
			fx := f.fix(t, "")
			if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "pr-merge", PRNumber: fx.pr}); err != nil {
				t.Fatal(err)
			}
			claim, err := f.svc.claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := f.svc.evaluate(ctx, claim, "", f.base, fx.head, fx.files)
			if err != nil || receipt.Outcome != "passed" {
				t.Fatalf("%+v %v", receipt, err)
			}
			f.tamper(t, edit, f.svc.Workspace)
			if _, err := f.svc.promote(ctx, operation{}, receipt.CandidateID, f.base.Generation); err == nil {
				t.Fatal("promoted on a receipt that does not verify")
			}
			if active, _ := f.svc.Baseline(ctx); active != f.base {
				t.Fatalf("the active revision moved: %+v", active)
			}
		})
	}
	// Control: the same flow with nothing edited promotes.
	f := newExecFx(t, "near", true)
	fx := f.fix(t, "")
	f.release(t, fx)
}

// 35-F: enabling the gate changes what a receipt was evaluated against. A
// receipt from before is not reused as if it had been replayed, and turning the
// gate off keeps the earlier identity.
func Test35FEnablingTheGateChangesTheEvaluatorAndDatasetIdentity(t *testing.T) {
	f := newExecFx(t, "stale", false)
	offDataset, _, err := f.svc.dataset()
	if err != nil {
		t.Fatal(err)
	}
	offEvaluator := f.svc.evaluator()
	f.svc.Execution = ExecutionGate{Enabled: true, DatasetPath: execDatasetPath(t)}
	onDataset, _, err := f.svc.dataset()
	if err != nil || onDataset == offDataset || f.svc.evaluator() == offEvaluator {
		t.Fatalf("the digests ignore the gate: %v", err)
	}
	one := f.svc.evaluator()
	f.svc.Execution.Repetitions = 2
	if f.svc.evaluator() == one {
		t.Fatal("the evaluator ignores the repetitions")
	}
	f.svc.Execution = ExecutionGate{Enabled: true, DatasetPath: execDatasetPath(t), RequireProof: true}
	if f.svc.evaluator() == one {
		t.Fatal("the evaluator ignores RequireProof")
	}
	f.svc.Execution = ExecutionGate{}
	if f.svc.evaluator() != offEvaluator {
		t.Fatal("a disabled gate changed the evaluator identity")
	}
}

// 35-F: an operator replay of two releases is recorded and is repeatable, an
// unknown or foreign target is refused, and a candidate that has expired
// cannot be bound.
func Test35FOperatorReplayIsRecordedAndRefusesForeignTargets(t *testing.T) {
	f := newExecFx(t, "near", false)
	ctx := t.Context()
	fx := f.fix(t, "")
	release := f.release(t, fx)
	job := ReplayJob{EvaluationID: "operator-1", Dataset: f.ds, BaselineReleaseID: f.base.ReleaseID, ReleaseID: release, Actor: "operator-1"}
	rec, rep, dec, err := f.svc.Replay(ctx, job)
	if err != nil || dec.Outcome != replay.DecisionPass || rec.CandidateKind != replay.CandidateRelease || rep.Paired.Improved != 1 {
		t.Fatalf("%+v %+v %+v %v", rec, dec, rep.Paired, err)
	}
	again, _, _, err := f.svc.Replay(ctx, job)
	if err != nil || again.Digest != rec.Digest || again.ComparisonID != rec.ComparisonID {
		t.Fatalf("a repeat made a new receipt: %+v %v", again, err)
	}
	if n := f.count(t, `SELECT count(*) FROM execution_comparisons WHERE workspace_id=$1`, f.svc.Workspace); n != 1 {
		t.Fatalf("%d comparisons", n)
	}
	for name, bad := range map[string]ReplayJob{
		"unknown baseline":  {EvaluationID: "x1", Dataset: f.ds, BaselineReleaseID: uuid.NewString(), ReleaseID: release},
		"unknown candidate": {EvaluationID: "x2", Dataset: f.ds, BaselineReleaseID: f.base.ReleaseID, CandidateID: uuid.NewString()},
		"unknown release":   {EvaluationID: "x3", Dataset: f.ds, BaselineReleaseID: f.base.ReleaseID, ReleaseID: uuid.NewString()},
		"no target":         {EvaluationID: "x4", Dataset: f.ds, BaselineReleaseID: f.base.ReleaseID},
	} {
		if _, _, _, err := f.svc.Replay(ctx, bad); !errors.Is(err, ErrReplayTarget) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A release id of another workspace is a missing release.
	other := f.otherWorkspace(t)
	if _, _, _, err := other.Replay(ctx, ReplayJob{EvaluationID: "x5", Dataset: f.ds, BaselineReleaseID: f.base.ReleaseID, ReleaseID: release}); !errors.Is(err, ErrReplayTarget) {
		t.Fatalf("a release of another workspace: %v", err)
	}
	// A retained private candidate can be replayed by id, and cannot be bound
	// once its window has closed.
	active, err := f.svc.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := f.svc.evaluate(ctx, operation{retain: true}, "", active, "", execTree(t, "reviewed"))
	if err != nil {
		t.Fatal(err)
	}
	if rec, _, dec, err := f.svc.Replay(ctx, ReplayJob{EvaluationID: "operator-2", Dataset: f.ds, BaselineReleaseID: active.ReleaseID, CandidateID: staged.CandidateID, Actor: "operator-1"}); err != nil ||
		rec.CandidateKind != replay.CandidatePrivate || dec.Outcome != replay.DecisionPass {
		t.Fatalf("candidate replay: %+v %+v %v", rec, dec, err)
	}
	f.tamper(t, `UPDATE publication_candidates SET expires_at=clock_timestamp()-interval '1 second' WHERE workspace_id=$1 AND id=$2::uuid`, f.svc.Workspace, staged.CandidateID)
	if _, _, err := f.svc.CandidateReader(ctx, staged.CandidateID); !errors.Is(err, ErrReplayTarget) {
		t.Fatalf("an expired candidate: %v", err)
	}
	if _, _, err := other.CandidateReader(ctx, staged.CandidateID); !errors.Is(err, ErrReplayTarget) {
		t.Fatalf("a candidate of another workspace: %v", err)
	}
}

func (f *execFx) otherWorkspace(t *testing.T) *Service {
	t.Helper()
	ctx := t.Context()
	ws := "exec-other-" + uuid.NewString()
	if err := f.admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: f.svc.Identity.Repository}); err != nil {
		t.Fatal(err)
	}
	other := *f.svc
	other.Workspace = ws
	return &other
}

// 35-E and 25-F: execution proof is withdrawn by a rollback exactly as
// retrieval proof is. The gap keeps its verified state, its effect on the
// release that is no longer served becomes inactive, and revalidating the
// rollback target runs the same gate.
func Test35ERollbackWithdrawsExecutionProofWithoutResettingTheGap(t *testing.T) {
	f := newExecFx(t, "near", true)
	ctx := t.Context()
	fx := f.fix(t, "exec-dedupe-key")
	f.release(t, fx)
	if state, proof := f.gapState(t, fx.gap); state != domain.StateVerified || proof != "execution" {
		t.Fatalf("%s %s", state, proof)
	}
	cf := &controlFixture{svc: f.svc, forge: f.forge, admin: f.admin, base: f.base}
	cf.ops = cf.operatorService(t, f.forge)
	operator, err := NewOperator("ops-alice")
	if err != nil {
		t.Fatal(err)
	}
	if cf.control, err = NewControl(cf.ops, operator); err != nil {
		t.Fatal(err)
	}
	active, err := f.svc.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cf.control.Rollback(ctx, cf.req(active.Generation, "maintenance", f.base.SHA)); err != nil {
		t.Fatalf("rollback to the earlier release: %v", err)
	}
	if ok, why, err := f.svc.GapEffective(ctx, fx.gap); err != nil || ok || why != "inactive" {
		t.Fatalf("after rollback: %t %q %v", ok, why, err)
	}
	if state, proof := f.gapState(t, fx.gap); state != domain.StateVerified || proof != "execution" {
		t.Fatalf("a rollback rewrote the gap: %s %s", state, proof)
	}
}

// Execution proof reads the receipt that installed the release now, as
// reconciliation does, not the release row's first receipt: after a
// re-promotion under another receipt, the old comparison proves nothing.
func TestExecutionProofReadsTheActiveReceipt(t *testing.T) {
	f := newExecFx(t, "near", true)
	ctx := t.Context()
	fx := f.fix(t, "exec-dedupe-key")
	release := f.release(t, fx)
	proof := func() replay.Proof {
		t.Helper()
		var p replay.Proof
		if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			p, err = f.svc.executionProofTx(ctx, tx, release, fx.gap)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := proof(); !p.Proven {
		t.Fatalf("proof under the installing receipt: %+v", p)
	}
	// A later receipt for the same release, with no comparison of its own.
	other := uuid.NewString()
	f.tamper(t, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
		SELECT workspace_id,$2::uuid,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results
		FROM publication_receipts r WHERE r.workspace_id=$1 AND r.candidate_id=(SELECT receipt_id FROM knowledge_releases WHERE workspace_id=$1 AND id=$3::uuid)`,
		f.svc.Workspace, other, release)
	f.tamper(t, `UPDATE workspaces SET active_publication_receipt_id=$2::uuid WHERE id=$1`, f.svc.Workspace, other)
	if p := proof(); p.Proven || p.Reason != "comparison-missing" {
		t.Fatalf("proof read an older receipt: %+v", p)
	}
}
