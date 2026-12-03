package workflows

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	skill  = "skills/dedupe/SKILL.md"
	before = "deduplicate by `movementId`\nkeep this line\n"
	after  = "deduplicate by `eventId`\nkeep this line\n"
)

type humanRig struct {
	t     *testing.T
	ws    string
	app   *postgres.DB
	admin *postgres.DB
	repo  *publish.Memory
	steps *Steps
	store *feedback.Store
	base  string
}

func newHumanRig(t *testing.T) *humanRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "human-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge", PublishedSHA: "abc00001"}); err != nil {
		t.Fatal(err)
	}
	repo := publish.NewMemory("abc00001", map[string]string{skill: before, "index.md": "# index\n"})
	store := &feedback.Store{DB: app}
	return &humanRig{t: t, ws: ws, app: app, admin: admin, repo: repo, store: store, base: "abc00001",
		steps: &Steps{Workspace: ws, DB: app, Publisher: repo, Feedback: store}}
}

// openedPR is a proposal whose pull request is open on the fixture forge.
type openedPR struct {
	PropID string
	Number int
	Edits  map[string]string
}

// open persists a proposal row and opens its pull request on the fixture forge.
func (r *humanRig) open() (openedPR, string) {
	r.t.Helper()
	id := uuid.NewString()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update')`, id, r.ws, uuid.NewString())
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	res, err := r.repo.CreatePullRequest(context.Background(), publish.Request{ExpectedBase: r.base, Branch: "curator/" + id, Files: map[string]string{skill: after}})
	if err != nil {
		r.t.Fatal(err)
	}
	return openedPR{PropID: id, Number: res.Number, Edits: map[string]string{skill: after}}, id
}

// captureMerged does what the investigation's review check does once the forge
// reports a merge: it records the human edits against the approved head, then
// marks the cited feedback merged.
func (r *humanRig) captureMerged(ctx context.Context, opened openedPR, mergeSHA string) error {
	pr, err := r.repo.PullRequest(ctx, opened.Number)
	if err != nil {
		return err
	}
	if _, err := captureReview(ctx, r.store, r.repo, r.ws, opened.PropID, opened.Edits,
		reviewedPR{Number: opened.Number, BaseSHA: r.base, HeadSHA: pr.HeadSHA, MergeSHA: mergeSHA}, nil); err != nil {
		return err
	}
	return r.activities().disposeFeedback(ctx, investigation.Input{WorkspaceID: r.ws}, opened.PropID, feedback.DispositionMerged)
}

func (r *humanRig) activities() *InvestigationActivities {
	return &InvestigationActivities{Steps: *r.steps}
}

func (r *humanRig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// 29-D: a human edit is captured once with the PR head and merge digests, a
// replayed publish adds nothing, and the cited feedback of the proposal is
// marked merged.
func Test29DHumanEditIsCapturedOnceAndMarksFeedbackMerged(t *testing.T) {
	r := newHumanRig(t)
	ctx := context.Background()
	opened, proposal := r.open()
	ack, err := r.store.Submit(ctx, feedback.Submission{WorkspaceID: r.ws, Principal: auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: "agent-a"}, Channel: feedback.ChannelMCP,
		KnowledgeURI: "kb://fixture/dedupe", Revision: "abc00001", Observation: "The dedupe key is outdated: it should be eventId."})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := r.store.LinkProposalTx(ctx, tx, r.ws, feedback.LinkInput{ProposalID: proposal, Offered: []string{ack.ID}, Cited: []string{ack.ID}, AffectedPaths: []string{skill}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.repo.Revise(opened.Number, skill, after+"REVIEWED_SENTENCE\n"); err != nil {
		t.Fatal(err)
	}
	merged, err := r.repo.HumanMerge(opened.Number)
	if err != nil {
		t.Fatal(err)
	}
	// No merge records nothing.
	if err := r.captureMerged(ctx, opened, ""); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("an unmerged proposal captured %d changes", n)
	}
	for range 2 {
		if err := r.captureMerged(ctx, opened, merged); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1 AND proposal_id::text=$2 AND stage='review-edit' AND change_kind='addition' AND path=$3 AND head_sha<>'' AND merge_sha=$4`,
		r.ws, proposal, skill, merged); n != 1 {
		t.Fatalf("captured human additions = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1`, r.ws); n != 1 {
		t.Fatalf("captured changes = %d, want exactly the reviewer's line", n)
	}
	if n := r.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1 AND disposition='merged' AND feedback_id::text=$2`, r.ws, ack.ID); n != 1 {
		t.Fatal("the cited feedback was not marked merged")
	}
	if n := r.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatal("a human edit opened a gap")
	}
}

// 29-D: a merge of an unchanged proposal records nothing, so it cannot start a
// follow-up of its own.
func Test29DUnchangedMergeStartsNoFollowUp(t *testing.T) {
	r := newHumanRig(t)
	ctx := context.Background()
	opened, _ := r.open()
	merged, err := r.repo.HumanMerge(opened.Number)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.captureMerged(ctx, opened, merged); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT (SELECT count(*) FROM review_corrections WHERE workspace_id=$1)+(SELECT count(*) FROM feedback WHERE workspace_id=$1)+(SELECT count(*) FROM gap_reports WHERE workspace_id=$1)`, r.ws); n != 0 {
		t.Fatalf("an unchanged merge produced %d rows", n)
	}
}

// 29-D: a rejected proposal releases its feedback without consuming it.
func Test29ERejectedProposalReleasesFeedback(t *testing.T) {
	r := newHumanRig(t)
	ctx := context.Background()
	_, proposal := r.open()
	ack, err := r.store.Submit(ctx, feedback.Submission{WorkspaceID: r.ws, Principal: auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: "agent-a"}, Channel: feedback.ChannelMCP,
		KnowledgeURI: "kb://fixture/dedupe", Revision: "abc00001", Observation: "The dedupe key is outdated: it should be eventId."})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := r.store.LinkProposalTx(ctx, tx, r.ws, feedback.LinkInput{ProposalID: proposal, Offered: []string{ack.ID}, Cited: []string{ack.ID}, AffectedPaths: []string{skill}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.activities().disposeFeedback(ctx, investigation.Input{WorkspaceID: r.ws}, proposal, feedback.DispositionRejected); err != nil {
		t.Fatal(err)
	}
	rec, err := r.store.Get(ctx, r.ws, ack.ID)
	if err != nil || rec.Class.Status != feedback.StatusClassified || rec.Links[0].Disposition != feedback.DispositionRejected {
		t.Fatalf("after rejection: %+v %v", rec, err)
	}
	if n := r.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1 AND consumed_at IS NOT NULL`, r.ws); n != 0 {
		t.Fatal("a rejection consumed feedback")
	}
}
