package workflows

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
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

// open persists a proposal row and opens its pull request on the fixture forge.
func (r *humanRig) open() (Opened, string) {
	r.t.Helper()
	id := uuid.NewString()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update')`, id, r.ws, uuid.NewString())
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	prop := curator.Proposal{Decision: "update", Edits: []curator.Edit{{Path: skill, Old: "deduplicate by `movementId`", New: "deduplicate by `eventId`"}}}
	res, err := r.repo.CreatePullRequest(context.Background(), publish.Request{ExpectedBase: r.base, Branch: "curator/" + id, Files: map[string]string{skill: after}})
	if err != nil {
		r.t.Fatal(err)
	}
	return Opened{Prepared: Prepared{PropID: id, Proposal: prop, BaseSHA: r.base, Files: map[string]string{skill: after}}, Number: res.Number, HeadSHA: res.HeadSHA, Branch: res.Branch}, id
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
	// An unverified merge claim records nothing.
	if err := r.steps.captureMerged(ctx, opened, ReviewSignal{Merged: true, MergeSHA: "not-the-head"}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT count(*) FROM review_corrections WHERE workspace_id=$1`, r.ws); n != 0 {
		t.Fatalf("an unverified merge captured %d changes", n)
	}
	signal := ReviewSignal{Merged: true, MergeSHA: merged}
	for range 2 {
		if err := r.steps.captureMerged(ctx, opened, signal); err != nil {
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
	if err := r.steps.captureMerged(ctx, opened, ReviewSignal{Merged: true, MergeSHA: merged}); err != nil {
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
	if err := r.steps.disposeFeedback(ctx, proposal, feedback.DispositionRejected); err != nil {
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
