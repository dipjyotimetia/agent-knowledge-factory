package workflows

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/enums/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

type reconcileFixture struct {
	t     *testing.T
	admin *postgres.DB
	ws    string
	store investigation.Store
}

func newReconcileFixture(t *testing.T, slots int) *reconcileFixture {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "reconcile-" + uuid.NewString()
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
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2,publication_hold=false WHERE id=$1`, ws, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return &reconcileFixture{t: t, admin: admin, ws: ws, store: investigation.Store{DB: app, Workspace: ws, PolicyVersion: "v1", MaxConcurrent: slots}}
}

func (f *reconcileFixture) enqueue(store investigation.Store, name string) investigation.Input {
	f.t.Helper()
	ctx := context.Background()
	g, err := gaps.NewService(store.DB).Report(ctx, domain.GapReport{WorkspaceID: f.ws, AgentRunID: name, TaskKind: "test", Category: domain.CategoryMissingProcedure,
		Summary: "Need a procedure for " + name, Observed: "Documentation missing for " + name, Expected: "Procedure for " + name, ClientEventID: name}, "fixture")
	if err != nil {
		f.t.Fatal(err)
	}
	in, err := store.Enqueue(ctx, g.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return in
}

func (f *reconcileFixture) exec(query string, args ...any) {
	f.t.Helper()
	if err := f.admin.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reconcileFixture) state(id string) string {
	f.t.Helper()
	var s string
	if err := f.admin.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM investigation_attempts WHERE workspace_id=$1 AND id=$2`, f.ws, id).Scan(&s)
	}); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func running() *client.WorkflowExecutionDescription {
	return &client.WorkflowExecutionDescription{RawResponse: &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING}}}
}

// A call that runs out of time returns a cursor after the last attempt it
// visited, and the next call continues from there, so later attempts are
// not starved by the earlier ones.
func TestReconcileResumesWhereTheDeadlineStoppedIt(t *testing.T) {
	f := newReconcileFixture(t, 3)
	ctx := context.Background()
	for _, name := range []string{"a", "b", "c"} {
		f.enqueue(f.store, name)
	}
	starts, err := f.store.Starts(ctx)
	if err != nil || len(starts) != 3 {
		t.Fatalf("starts %d %v", len(starts), err)
	}
	for _, in := range starts {
		if err := f.store.Started(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].AttemptID < starts[j].AttemptID })
	run, cancel := context.WithCancel(ctx)
	seen := map[string]int{}
	c := &mocks.Client{}
	c.On("DescribeWorkflow", mock.Anything, mock.Anything, "").Run(func(args mock.Arguments) {
		seen[args.String(1)]++
		cancel() // the deadline passes during the first describe
	}).Return(running(), nil)
	starter := AttemptStarter{Client: c, Store: f.store}
	next, err := starter.Reconcile(run, "")
	if err == nil || next != starts[0].AttemptID {
		t.Fatalf("first call next=%q err=%v", next, err)
	}
	if next, err = starter.Reconcile(ctx, next); err != nil || next != "" {
		t.Fatalf("second call next=%q err=%v", next, err)
	}
	for _, in := range starts {
		if seen[investigation.WorkflowID(in)] != 1 {
			t.Fatalf("visits %v", seen)
		}
	}
}

// Queued attempts pinned to an older policy are never promoted, so they are
// ended and stop blocking their gap. A running attempt pinned to an older
// policy that is not dispatched is ended only after a grace period, so a
// rolling configuration change does not end an attempt another replica has
// just promoted.
func TestReconcileEndsOldPolicyQueuedAndStrandedAttempts(t *testing.T) {
	f := newReconcileFixture(t, 1)
	ctx := context.Background()
	old := f.store
	promoted := f.enqueue(old, "promoted")
	if starts, err := old.Starts(ctx); err != nil || len(starts) != 1 {
		t.Fatalf("starts %d %v", len(starts), err)
	}
	queued := f.enqueue(old, "queued") // no slot: stays queued
	changed := f.store
	changed.PolicyVersion = "v2"
	c := &mocks.Client{}
	if _, err := (AttemptStarter{Client: c, Store: changed}).Reconcile(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s := f.state(queued.AttemptID); s != "cancelled" {
		t.Fatalf("an old-policy queued attempt is %s", s)
	}
	if s := f.state(promoted.AttemptID); s != "running" {
		t.Fatalf("a just-promoted attempt was ended: %s", s)
	}
	f.exec(`UPDATE investigation_attempts SET promoted_at=now()-interval '11 minutes' WHERE workspace_id=$1 AND id=$2`, f.ws, promoted.AttemptID)
	if _, err := (AttemptStarter{Client: c, Store: changed}).Reconcile(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s := f.state(promoted.AttemptID); s != "failed" {
		t.Fatalf("a stranded old-policy attempt is %s", s)
	}
	// Both gaps can be investigated again under the new policy.
	if _, err := changed.Enqueue(ctx, queued.GapID); err != nil {
		t.Fatalf("the gap of the ended queued attempt is blocked: %v", err)
	}
}

// A failed listing is reported as ErrReconcileList, so the worker backs off,
// and the cursor is kept for the next try.
func TestReconcileReportsAFailedListing(t *testing.T) {
	f := newReconcileFixture(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	next, err := (AttemptStarter{Client: &mocks.Client{}, Store: f.store}).Reconcile(ctx, "cursor")
	if !errors.Is(err, ErrReconcileList) || next != "cursor" {
		t.Fatalf("next %q err %v", next, err)
	}
}
