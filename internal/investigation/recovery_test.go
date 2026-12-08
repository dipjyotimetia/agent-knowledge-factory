package investigation

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type recoveryFixture struct {
	t     *testing.T
	admin *postgres.DB
	store Store
	gaps  *gaps.Service
}

func newRecoveryFixture(t *testing.T, maxConcurrent int) *recoveryFixture {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "recovery-" + uuid.NewString()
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
	return &recoveryFixture{t: t, admin: admin, store: Store{DB: app, Workspace: ws, PolicyVersion: "v1", MaxConcurrent: maxConcurrent}, gaps: gaps.NewService(app)}
}

func (f *recoveryFixture) gap(name string) string {
	f.t.Helper()
	g, err := f.gaps.Report(context.Background(), domain.GapReport{WorkspaceID: f.store.Workspace, AgentRunID: name, TaskKind: "test",
		Category: domain.CategoryMissingProcedure, Summary: "Need a procedure for " + name, Observed: "Documentation missing for " + name,
		Expected: "Procedure for " + name, ClientEventID: name}, "fixture")
	if err != nil {
		f.t.Fatal(err)
	}
	return g.ID
}

func (f *recoveryFixture) exec(query string, args ...any) {
	f.t.Helper()
	if err := f.admin.WithWorkspace(context.Background(), f.store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *recoveryFixture) attempt(id string) (state, result string) {
	f.t.Helper()
	if err := f.admin.WithWorkspace(context.Background(), f.store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state,result FROM investigation_attempts WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, id).Scan(&state, &result)
	}); err != nil {
		f.t.Fatal(err)
	}
	return state, result
}

// An attempt pinned to an older curation policy can still be listed and
// ended, so a configuration change cannot orphan it in a slot.
func TestEndAndLiveWorkUnderAnOlderPolicyVersion(t *testing.T) {
	f := newRecoveryFixture(t, 1)
	ctx := context.Background()
	if _, err := f.store.Enqueue(ctx, f.gap("alpha")); err != nil {
		t.Fatal(err)
	}
	starts, err := f.store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		t.Fatalf("starts %v %v", starts, err)
	}
	if err := f.store.Started(ctx, starts[0]); err != nil {
		t.Fatal(err)
	}
	changed := f.store
	changed.PolicyVersion = "v2"
	listed, err := changed.Live(ctx, "")
	if err != nil || len(listed) != 1 || listed[0].Input != starts[0] {
		t.Fatalf("live %+v %v", listed, err)
	}
	live := []Input{listed[0].Input}
	if _, err := changed.Acquire(ctx, live[0], "prepare", "digest"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a curation step ran under a changed policy: %v", err)
	}
	if err := changed.End(ctx, live[0], "failed"); err != nil {
		t.Fatal(err)
	}
	if state, result := f.attempt(live[0].AttemptID); state != "failed" || result != "activity-failed" {
		t.Fatalf("attempt %s %s", state, result)
	}
	if live, err := changed.Live(ctx, ""); err != nil || len(live) != 0 {
		t.Fatalf("ended attempt still live %+v %v", live, err)
	}
}

// A pending pull request no longer traps its gap: the operator retry reopens
// the open step under the deterministic branch, frees the old reservation and
// queues the attempt for dispatch.
func TestRetryPendingPRReopensTheOpenStep(t *testing.T) {
	f := newRecoveryFixture(t, 1)
	ctx := context.Background()
	gap := f.gap("beta")
	if _, err := f.store.Enqueue(ctx, gap); err != nil {
		t.Fatal(err)
	}
	starts, err := f.store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		t.Fatalf("starts %v %v", starts, err)
	}
	in := starts[0]
	if err := f.store.Started(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RetryPendingPR(ctx, gap); !errors.Is(err, ErrMismatch) {
		t.Fatalf("retried a gap without a pending pull request: %v", err)
	}
	prepare, err := f.store.Acquire(ctx, in, "prepare", "input")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Finish(ctx, prepare, "running", "prepared", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Acquire(ctx, in, "open", "request"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReservePR(ctx, in, "digest-1", "curator/"+in.AttemptID, in.BaseReleaseID); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE operation_ledger SET status='failed',lease_until=NULL WHERE workspace_id=$1 AND attempt_id=$2 AND kind='open'`, f.store.Workspace, in.AttemptID)
	if err := f.store.End(ctx, in, "failed"); err != nil {
		t.Fatal(err)
	}
	if state, result := f.attempt(in.AttemptID); state != "failed" || result != "pending-pr-failed" {
		t.Fatalf("attempt %s %s", state, result)
	}
	if _, err := f.store.Enqueue(ctx, gap); !errors.Is(err, ErrTerminal) {
		t.Fatalf("a fresh attempt started while the pull request is ambiguous: %v", err)
	}
	// Under a changed configuration the open step may not run: it could open
	// a pull request the current policy never vetted.
	changed := f.store
	changed.PolicyVersion = "v2"
	if _, err := changed.RetryPendingPR(ctx, gap); !errors.Is(err, ErrPolicyChanged) {
		t.Fatalf("retry under a changed policy: %v", err)
	}
	retried, err := f.store.RetryPendingPR(ctx, gap)
	if err != nil || retried != in {
		t.Fatalf("retry %+v %v", retried, err)
	}
	if state, result := f.attempt(in.AttemptID); state != "running" || result != "operator-retry" {
		t.Fatalf("attempt %s %s", state, result)
	}
	if prior, err := f.store.PriorPR(ctx, in, "digest-2", "curator/"+in.AttemptID); err != nil || prior {
		t.Fatalf("the replaced reservation still pins the request: %v %v", prior, err)
	}
	if _, err := f.store.Acquire(ctx, in, "open", "request"); err != nil {
		t.Fatalf("open step was not reopened: %v", err)
	}
	if err := f.store.ReservePR(ctx, in, "digest-2", "curator/"+in.AttemptID, in.BaseReleaseID); err != nil {
		t.Fatalf("re-reserve: %v", err)
	}
	if err := f.store.ReservePR(ctx, in, "digest-3", "curator/"+in.AttemptID, in.BaseReleaseID); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a live reservation was replaced: %v", err)
	}
	again, err := f.store.Starts(ctx)
	if err != nil || len(again) != 1 || again[0] != in {
		t.Fatalf("retried attempt was not offered for dispatch: %+v %v", again, err)
	}
}

// A gap reopened by a transient abstention is drained again, after a delay
// and a bounded number of times.
func TestDrainRetriesTransientAbstentionsWithABound(t *testing.T) {
	f := newRecoveryFixture(t, 4)
	ctx := context.Background()
	gap := f.gap("gamma")
	page := func() bool {
		t.Helper()
		ids, err := f.store.Page(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if id == gap {
				return true
			}
		}
		return false
	}
	abstain := func() {
		t.Helper()
		in, err := f.store.Enqueue(ctx, gap)
		if err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE investigation_attempts SET state='completed',result=$3,ended_at=now() WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID, ResultTransient)
		f.exec(`UPDATE gap_reports SET state='triaged' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, gap)
	}
	age := func() {
		f.exec(`UPDATE investigation_attempts SET ended_at=ended_at-interval '2 hours' WHERE workspace_id=$1 AND gap_id=$2`, f.store.Workspace, gap)
	}
	if !page() {
		t.Fatal("a new gap was not drained")
	}
	abstain()
	// The delay runs from the attempt's end, not from when it was queued.
	f.exec(`UPDATE investigation_attempts SET created_at=created_at-interval '2 hours' WHERE workspace_id=$1 AND gap_id=$2`, f.store.Workspace, gap)
	if page() {
		t.Fatal("drained again before the retry delay")
	}
	age()
	if !page() {
		t.Fatal("a transient abstention was never retried")
	}
	abstain()
	age()
	abstain()
	age()
	if page() {
		t.Fatalf("drained past %d automatic attempts", MaxAutoAttempts)
	}
	other := f.gap("delta")
	in, err := f.store.Enqueue(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE investigation_attempts SET state='completed',result='no-proposal',created_at=now()-interval '2 hours' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID)
	f.exec(`UPDATE gap_reports SET state='insufficient-evidence' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, other)
	ids, err := f.store.Page(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == other {
			t.Fatal("a gap closed for lack of evidence was drained")
		}
	}
	// A deterministic stop (an exhausted token budget, a provider refusal)
	// returns the gap to triaged for an operator, but the drain leaves it.
	budget := f.gap("epsilon")
	in, err = f.store.Enqueue(ctx, budget)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE investigation_attempts SET state='completed',result='no-proposal',created_at=now()-interval '2 hours',ended_at=now()-interval '2 hours' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID)
	f.exec(`UPDATE gap_reports SET state='triaged' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, budget)
	if ids, err = f.store.Page(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == budget {
			t.Fatal("a deterministic abstention was drained again")
		}
	}
}
