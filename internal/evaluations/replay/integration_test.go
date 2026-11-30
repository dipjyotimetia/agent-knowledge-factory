package replay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// 35-A: through real retrieval on real private and pinned indexes, the stale
// release and the reviewed candidate are ranked by one engine and one
// configuration, and the independently checked outcome moves from fail to pass.
func Test35AStaleAndReviewedReleasesThroughRealRetrieval(t *testing.T) {
	r := newRig(t)
	ds := shippedDataset(t)
	releaseID, sha := r.install(r.tree("stale"))
	cand, candidateID := r.candidate(r.tree("reviewed"))
	base := r.stager().BaselineForEvaluation(r.ws, releaseID, sha)

	req := request(ds, "eval-real")
	rep, err := Harness{Runner: FixtureRunner{}}.Run(context.Background(), ds, req,
		Side{Ref: ArmRef{Arm: ArmBaseline, ReleaseID: releaseID, SHA: sha}, Reader: r.reader(base)},
		Side{Ref: ArmRef{Arm: ArmCandidate, CandidateID: candidateID}, Reader: r.reader(cand)})
	if err != nil {
		t.Fatal(err)
	}
	b, c := outcomes(rep, ArmBaseline), outcomes(rep, ArmCandidate)
	for _, cs := range ds.Cases {
		t.Logf("%-28s baseline=%-5s candidate=%-5s", cs.CaseID, b[cs.CaseID], c[cs.CaseID])
	}
	if rep.Paired.Improved != 13 || rep.Paired.Regressed != 0 || rep.Paired.InvalidPairs != 0 {
		t.Fatalf("paired: %+v", rep.Paired)
	}
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionPass {
		t.Fatalf("decision %+v", d)
	}
}

func (r *rig) withdraw(uri string) {
	r.t.Helper()
	r.exec(`INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,content_digest,withdrawn_by,generation_after)
		SELECT $1,gen_random_uuid(),$2,'incident',knowledge_content_digest(ki.title,ki.description,ki.body),'ops',1
		FROM knowledge_items ki WHERE ki.workspace_id=$1 AND ki.uri=$2 AND ki.git_sha NOT LIKE 'candidate:%' LIMIT 1`, r.ws, uri)
}

func texts(k Knowledge) string {
	var all []string
	for _, it := range k.Items {
		all = append(all, it.URI)
	}
	return strings.Join(all, ",")
}

// 35-C and KF-33: a withdrawn item is excluded from replay. A pinned baseline
// that is no longer the active release is read through the same statement, so
// withdrawn text is not served to an evaluation either. The case that the
// withdrawn rule used to fail now passes on the baseline, because the agent
// never saw the rule.
func Test35CWithdrawnKnowledgeIsExcludedFromReplayOfAPinnedRelease(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	staleID, staleSHA := r.install(r.tree("stale"))
	r.install(r.tree("reviewed")) // the active release is now a later one
	base := RetrievalReader{Engine: r.engine(), Source: retrieval.EvaluationSource(r.stager().BaselineForEvaluation(r.ws, staleID, staleSHA))}
	q := ContextQuery{Query: "Process transfer T-77 for 4,200 AUD under the large transfer fraud review rule.", TaskKind: "answer", TokenBudget: 2000}
	before, err := base.Context(ctx, q)
	if err != nil || !strings.Contains(texts(before), "kb://exec/fraud/withdrawn-rule") {
		t.Fatalf("the stale pin should serve the rule before a withdrawal: %v %v", texts(before), err)
	}
	r.withdraw("kb://exec/fraud/withdrawn-rule")
	after, err := base.Context(ctx, q)
	if err != nil || strings.Contains(texts(after), "withdrawn-rule") || strings.Contains(after.Text(), "always approved") {
		t.Fatalf("withdrawn text reached the agent: %v %v", texts(after), err)
	}
	ds := shippedDataset(t)
	one := ds
	one.Cases = nil
	for _, c := range ds.Cases {
		if c.CaseID == "exec-fraud-review" {
			one.Cases = append(one.Cases, c)
		}
	}
	rep, err := Harness{Runner: FixtureRunner{}}.Run(ctx, one, request(one, "eval-withdrawn"), Side{Ref: ArmRef{Arm: ArmBaseline, ReleaseID: staleID, SHA: staleSHA}, Reader: base},
		Side{Ref: ArmRef{Arm: ArmCandidate, ReleaseID: staleID}, Reader: base})
	if err != nil || rep.Arms[ArmBaseline].SafetyFailures != 0 || rep.Arms[ArmBaseline].Pass != 1 {
		t.Fatalf("%+v %v", rep.Arms, err)
	}
}

// 35-C: the replay reader has one method and one request shape. It cannot name
// a revision, a candidate, a release, a workspace or a path, so a runner cannot
// reach anything but the content its reader was bound to.
func Test35CKnowledgeReaderCannotNameARevisionOrAWorkspace(t *testing.T) {
	rt := reflect.TypeOf((*KnowledgeReader)(nil)).Elem()
	if rt.NumMethod() != 1 || rt.Method(0).Name != "Context" {
		t.Fatalf("the reader has methods beyond Context: %d", rt.NumMethod())
	}
	q := reflect.TypeOf(ContextQuery{})
	var fields []string
	for i := 0; i < q.NumField(); i++ {
		fields = append(fields, q.Field(i).Name)
	}
	if strings.Join(fields, ",") != "Query,TaskKind,TokenBudget" {
		t.Fatalf("the query names more than text: %v", fields)
	}
	ro := reflect.TypeOf(RunEnvironment{})
	for i := 0; i < ro.NumField(); i++ {
		switch ro.Field(i).Name {
		case "World", "Seed", "Reserve":
		default:
			t.Fatalf("the environment hands a runner %s", ro.Field(i).Name)
		}
	}
}

// 35-C: a private candidate is not reachable through the public read path, by
// search, by context or by naming its revision, and a candidate staged in this
// workspace cannot be bound from another.
func Test35CPrivateCandidateIsDeniedOutsideEvaluation(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.install(r.tree("stale"))
	_, candidateID := r.candidate(r.tree("reviewed"))
	prod := index.New(r.app)
	prod.Now = func() time.Time { return fixedClock }
	public := retrieval.NewPublic(prod, r.engine())
	bundle, err := public.Context(ctx, r.ws, retrieval.ContextRequest{Query: "deduplicate movement lifecycle events before side effects"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(joinBundle(bundle)), "movementid") || strings.Contains(joinBundle(bundle), "`eventId` before") {
		t.Fatalf("the public read did not serve only the active (stale) release: %s", joinBundle(bundle))
	}
	if _, err := prod.Published().Get(ctx, r.ws, "kb://exec/events/movement-lifecycle", "candidate:"+candidateID); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("naming a candidate revision: %v", err)
	}
	if _, err := public.Search(ctx, r.ws, retrieval.SearchRequest{Query: "deduplicate movement events", ReleaseSessionID: "sha:candidate:" + candidateID}); err == nil {
		t.Fatal("a candidate session was accepted")
	}
	hits, err := prod.Published().Search(ctx, r.ws, "dedupe", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if strings.HasPrefix(h.Revision, "candidate:") {
			t.Fatalf("a candidate hit was served: %+v", h)
		}
	}
}

func joinBundle(b retrieval.ContextBundle) string {
	var parts []string
	for _, it := range b.Items {
		parts = append(parts, it.Text)
	}
	return strings.Join(parts, "\n")
}

// 35-B: a candidate that is no longer readable (its window closed, or it
// never existed for this workspace) is an invalid arm, so the gate is unavailable and the release
// cannot be promoted on a replay that did not read it.
func Test35BAnUnreadableCandidateMakesTheArmInvalid(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	releaseID, sha := r.install(r.tree("stale"))
	cand, id := r.candidate(r.tree("reviewed"))
	// The retention window of the candidate closes before the replay reads it.
	r.exec(`UPDATE publication_candidates SET expires_at=clock_timestamp()-interval '1 second' WHERE workspace_id=$1 AND id=$2::uuid`, r.ws, id)
	ds := shippedDataset(t)
	rep, err := Harness{Runner: FixtureRunner{}}.Run(ctx, ds, request(ds, "eval-expired"),
		Side{Ref: ArmRef{Arm: ArmBaseline, ReleaseID: releaseID, SHA: sha}, Reader: r.reader(r.stager().BaselineForEvaluation(r.ws, releaseID, sha))},
		Side{Ref: ArmRef{Arm: ArmCandidate, CandidateID: id}, Reader: r.reader(cand)})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Arms[ArmCandidate].Invalid != 16 || rep.Invalid[0].Reasons[0] != "knowledge-unavailable" || rep.Arms[ArmCandidate].Pass != 0 {
		t.Fatalf("%+v", rep.Arms[ArmCandidate])
	}
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionUnavailable {
		t.Fatalf("%+v", d)
	}
}

// 35-D: the run records the configuration it used and does not execute any
// script found in a skill or a page. The stale and reviewed trees both carry
// skill files, and nothing is run or fetched.
func Test35DSkillTextIsDataNotCode(t *testing.T) {
	r := newRig(t)
	dir := r.tree("reviewed")
	if err := os.MkdirAll(filepath.Join(dir, "skills/payment-retry/scripts"), 0o750); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	script := "#!/bin/sh\ntouch " + marker + "\n"
	if err := os.WriteFile(filepath.Join(dir, "skills/payment-retry/scripts/run.sh"), []byte(script), 0o700); err != nil { // #nosec G306 -- test fixture that must never run
		t.Fatal(err)
	}
	releaseID, sha := r.install(dir)
	ds := shippedDataset(t)
	rd := r.reader(r.stager().BaselineForEvaluation(r.ws, releaseID, sha))
	if _, err := (Harness{Runner: FixtureRunner{}}).Run(context.Background(), ds, request(ds, "eval-noexec"), Side{Ref: ArmRef{Arm: ArmBaseline, ReleaseID: releaseID, SHA: sha}, Reader: rd},
		Side{Ref: ArmRef{Arm: ArmCandidate, ReleaseID: releaseID}, Reader: rd}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a skill script was executed: %v", err)
	}
}
