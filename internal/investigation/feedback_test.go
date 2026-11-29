package investigation

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const durableText = "The documented procedure is outdated and should be revised: "

type fbRig struct {
	t     *testing.T
	admin *postgres.DB
	app   *postgres.DB
	ws    string
	base  string
	store Store
	gaps  *gaps.Service
	fb    feedback.Store
}

func newFBRig(t *testing.T) *fbRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "fbk-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	base := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
            tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
            VALUES($1,$2,0,'',0,'base','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, base); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
            VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2,publication_hold=false,published_sha='base' WHERE id=$1`, ws, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return &fbRig{t: t, admin: admin, app: app, ws: ws, base: base, store: Store{DB: app, Workspace: ws, PolicyVersion: "test"},
		gaps: gaps.NewService(app), fb: feedback.Store{DB: app}}
}

// gap reports a gap about one knowledge URI and queues its attempt.
func (r *fbRig) gap(name string) Input {
	r.t.Helper()
	g, err := r.gaps.Report(context.Background(), domain.GapReport{WorkspaceID: r.ws, AgentRunID: "run-" + name, TaskKind: "test", Category: domain.CategoryMissingProcedure,
		Summary: "Need a procedure for " + name, Observed: "Documentation missing for " + name, Expected: "Procedure for " + name,
		KnowledgeRefs: []string{"kb://fixture/" + name}, ClientEventID: name}, "fixture")
	if err != nil {
		r.t.Fatal(err)
	}
	in, err := r.store.Enqueue(context.Background(), g.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return r.start(in)
}

// start gives an attempt its base release, as Starts does.
func (r *fbRig) start(in Input) Input {
	r.t.Helper()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET base_release_id=$3 WHERE workspace_id=$1 AND id=$2`, r.ws, in.AttemptID, r.base)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	in.BaseReleaseID = r.base
	return in
}

// attempt adds another attempt for the same gap, as a controlled retry does.
func (r *fbRig) attempt(gap string) Input {
	r.t.Helper()
	id := uuid.NewString()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,base_release_id,policy_version,state) VALUES($1,$2,$3,$4,'test','completed')`,
			r.ws, id, gap, r.base)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return r.store.input(gap, id, r.base)
}

func (r *fbRig) submit(actor, name, text string) feedback.Ack {
	r.t.Helper()
	ack, err := r.fb.Submit(context.Background(), feedback.Submission{WorkspaceID: r.ws, Principal: auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: actor},
		Channel: feedback.ChannelMCP, KnowledgeURI: "kb://fixture/" + name, Revision: "base", Observation: text})
	if err != nil {
		r.t.Fatal(err)
	}
	return ack
}

func (r *fbRig) exec(query string, args ...any) {
	r.t.Helper()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *fbRig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// evidence gives an attempt one evidence snapshot of a class.
func (r *fbRig) evidence(in Input, digest, class string) {
	r.t.Helper()
	snap := uuid.NewString()
	r.exec(`INSERT INTO source_snapshots(id,workspace_id,location,digest,revision,observed_at,classification,content) VALUES($1,$2,$3,$4,'rev',now(),$5,'x')
		ON CONFLICT (workspace_id,location,revision) WHERE connection_id IS NULL DO NOTHING`, snap, r.ws, "github://x/"+digest, digest, class)
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id::text FROM source_snapshots WHERE workspace_id=$1 AND location=$2`, r.ws, "github://x/"+digest).Scan(&snap)
	}); err != nil {
		r.t.Fatal(err)
	}
	r.exec(`INSERT INTO attempt_evidence(workspace_id,attempt_id,evidence_id,snapshot_id,digest) VALUES($1,$2,$3,$4,$5)`, r.ws, in.AttemptID, digest, snap, digest)
}

// propose persists the attempt's proposal row and links the feedback it cites.
func (r *fbRig) propose(in Input, cited []string, paths, digests []string) feedback.LinkResult {
	r.t.Helper()
	r.exec(`INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update') ON CONFLICT DO NOTHING`,
		in.AttemptID, r.ws, in.GapID)
	var res feedback.LinkResult
	if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, err = r.fb.LinkProposalTx(ctx, tx, r.ws, feedback.LinkInput{ProposalID: in.AttemptID, AttemptID: in.AttemptID, GapID: in.GapID,
			Offered: cited, Cited: cited, AffectedPaths: paths, EvidenceDigests: digests})
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return res
}

// 29-A: two attempts that run at the same time each receive only the feedback
// that names their own knowledge. Unrelated feedback stays available, a retry
// of the selection returns the same set and a retry of the link adds nothing.
func Test29AConcurrentAttemptsReceiveOnlyRelevantFeedback(t *testing.T) {
	r := newFBRig(t)
	ctx := context.Background()
	a, b := r.gap("alpha"), r.gap("beta")
	fa := r.submit("agent-a", "alpha", durableText+"alpha")
	fb := r.submit("agent-b", "beta", durableText+"beta")
	fu := r.submit("agent-c", "unrelated", durableText+"unrelated")
	pref := r.submit("agent-a", "alpha", "I prefer short answers for alpha")
	other := r.submit("agent-a", "alpha", "Thanks, that was interesting")
	start := make(chan struct{})
	var wg sync.WaitGroup
	got := make([][]string, 2)
	errs := make([]error, 2)
	for i, in := range []Input{a, b} {
		wg.Go(func() {
			<-start
			got[i], errs[i] = r.store.Feedback(ctx, in)
		})
	}
	close(start)
	wg.Wait()
	for i := range errs {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
	}
	if len(got[0]) != 1 || !strings.Contains(got[0][0], "alpha") || len(got[1]) != 1 || !strings.Contains(got[1][0], "beta") {
		t.Fatalf("scoping: A=%v B=%v", got[0], got[1])
	}
	if again, err := r.store.Feedback(ctx, a); err != nil || len(again) != 1 {
		t.Fatalf("a retry changed the selection: %v %v", again, err)
	}
	idsA, err := r.store.FeedbackIDs(ctx, a)
	if err != nil || len(idsA) != 1 || idsA[0] != fa.ID {
		t.Fatalf("attempt A ids = %v", idsA)
	}
	// Nothing was consumed. Unrelated and unused feedback is untouched.
	if n := r.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1 AND consumed_at IS NOT NULL`, r.ws); n != 0 {
		t.Fatalf("%d feedback rows were marked consumed", n)
	}
	for _, id := range []string{fu.ID, pref.ID, other.ID} {
		if n := r.count(`SELECT count(*) FROM attempt_feedback WHERE workspace_id=$1 AND feedback_id::text=$2`, r.ws, id); n != 0 {
			t.Fatalf("%s was reserved by an attempt", id)
		}
	}
	// Each attempt links its own proposal once, however often the step retries.
	for range 3 {
		r.propose(a, []string{fa.ID}, []string{"a.md"}, []string{"d1"})
	}
	r.propose(b, []string{fb.ID}, []string{"b.md"}, []string{"d1"})
	if n := r.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1`, r.ws); n != 2 {
		t.Fatalf("link rows = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1 AND proposal_id::text=$2 AND feedback_id::text=$3`, r.ws, a.AttemptID, fa.ID); n != 1 {
		t.Fatal("attempt A is not linked to its own feedback")
	}
	if n := r.count(`SELECT count(*) FROM feedback_current WHERE workspace_id=$1 AND feedback_id::text=$2 AND status='classified'`, r.ws, fu.ID); n != 1 {
		t.Fatal("unrelated feedback lost its status")
	}
	// A third attempt still finds the unrelated feedback.
	c := r.gap("unrelated")
	if third, err := r.store.Feedback(ctx, c); err != nil || len(third) != 1 || !strings.Contains(third[0], "unrelated") {
		t.Fatalf("unrelated feedback was lost: %v %v", third, err)
	}
}

// 29-E: a rejected proposal leaves its feedback available. A new attempt may use
// it again only with new authoritative evidence, and never while another
// attempt's proposal still cites it on the same evidence.
func Test29ERejectedFeedbackIsReusedOnlyWithNewAuthoritativeEvidence(t *testing.T) {
	r := newFBRig(t)
	ctx := context.Background()
	first := r.gap("alpha")
	f := r.submit("agent-a", "alpha", durableText+"alpha")
	r.evidence(first, "sha256:d1", "contract")
	if got, err := r.store.Feedback(ctx, first); err != nil || len(got) != 1 {
		t.Fatalf("first attempt: %v %v", got, err)
	}
	if res := r.propose(first, []string{f.ID}, []string{"a.md"}, []string{"sha256:d1"}); res.Cited != 1 {
		t.Fatalf("first link: %+v", res)
	}
	// While the first proposal is open, a second attempt on the same evidence
	// does not get the feedback: no duplicate active investigation.
	second := r.attempt(first.GapID)
	r.evidence(second, "sha256:d1", "contract")
	if got, err := r.store.Feedback(ctx, second); err != nil || len(got) != 0 {
		t.Fatalf("an open proposal's feedback was offered again: %v %v", got, err)
	}
	// The reviewer rejects the first proposal. The feedback is released, not consumed.
	if n, err := r.fb.Dispose(ctx, r.ws, first.AttemptID, feedback.DispositionRejected); err != nil || n != 1 {
		t.Fatalf("dispose: %d %v", n, err)
	}
	rec, err := r.fb.Get(ctx, r.ws, f.ID)
	if err != nil || rec.Class.Status != feedback.StatusClassified || len(rec.Links) != 1 || rec.Links[0].Disposition != feedback.DispositionRejected {
		t.Fatalf("after rejection: %+v %v", rec, err)
	}
	// The same evidence cannot produce another proposal from it.
	third := r.attempt(first.GapID)
	r.evidence(third, "sha256:d1", "contract")
	if got, err := r.store.Feedback(ctx, third); err != nil || len(got) != 0 {
		t.Fatalf("feedback was reused without new evidence: %v %v", got, err)
	}
	// New secondary evidence is not authoritative evidence.
	fourth := r.attempt(first.GapID)
	r.evidence(fourth, "sha256:d1", "contract")
	r.evidence(fourth, "sha256:note", "secondary")
	if got, err := r.store.Feedback(ctx, fourth); err != nil || len(got) != 0 {
		t.Fatalf("secondary evidence unblocked rejected feedback: %v %v", got, err)
	}
	// New authoritative evidence reuses the same feedback.
	fifth := r.attempt(first.GapID)
	r.evidence(fifth, "sha256:d1", "contract")
	r.evidence(fifth, "sha256:d2", "policy")
	got, err := r.store.Feedback(ctx, fifth)
	if err != nil || len(got) != 1 {
		t.Fatalf("new authoritative evidence did not reuse the feedback: %v %v", got, err)
	}
	if res := r.propose(fifth, []string{f.ID}, []string{"a.md"}, []string{"sha256:d1", "sha256:d2"}); res.Cited != 1 || res.Duplicate != 0 {
		t.Fatalf("second link: %+v", res)
	}
	if n := r.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1 AND feedback_id::text=$2`, r.ws, f.ID); n != 2 {
		t.Fatalf("links = %d, want the rejected one and the new one", n)
	}
	if n := r.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id::text=$2 AND state IN ('queued','running','review','parked')`, r.ws, first.GapID); n > 1 {
		t.Fatalf("%d active investigations for one gap", n)
	}
	// A merged outcome closes it: the feedback is not offered for that release again.
	if _, err := r.fb.Dispose(ctx, r.ws, fifth.AttemptID, feedback.DispositionMerged); err != nil {
		t.Fatal(err)
	}
	sixth := r.attempt(first.GapID)
	r.evidence(sixth, "sha256:d1", "contract")
	r.evidence(sixth, "sha256:d2", "policy")
	r.evidence(sixth, "sha256:d3", "contract")
	if got, err := r.store.Feedback(ctx, sixth); err != nil || len(got) != 0 {
		t.Fatalf("merged feedback was offered again: %v %v", got, err)
	}
}

// 29-A: a stale-base requeue supersedes the old proposal's links and the new
// attempt may select the same feedback again.
func Test29ARequeueSupersedesLinksAndReleasesFeedback(t *testing.T) {
	r := newFBRig(t)
	ctx := context.Background()
	in := r.gap("alpha")
	f := r.submit("agent-a", "alpha", durableText+"alpha")
	r.evidence(in, "sha256:d1", "contract")
	if got, err := r.store.Feedback(ctx, in); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	r.propose(in, []string{f.ID}, []string{"a.md"}, []string{"sha256:d1"})
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := r.fb.DisposeTx(ctx, tx, r.ws, in.AttemptID, feedback.DispositionSuperseded)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	next := r.attempt(in.GapID)
	r.evidence(next, "sha256:d1", "contract")
	if got, err := r.store.Feedback(ctx, next); err != nil || len(got) != 1 {
		t.Fatalf("superseded feedback should be selectable again: %v %v", got, err)
	}
}
