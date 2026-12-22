package publication

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// controlFixture is a workspace with release A active in normal mode, a
// runtime-role service (the worker) and an operator-role control plane.
type controlFixture struct {
	svc     *Service
	ops     *Service
	control *Control
	forge   *publish.Memory
	admin   *postgres.DB
	files   map[string]string
	base    Baseline
}

func newControlFixture(t *testing.T) *controlFixture {
	t.Helper()
	svc, base, files := publicationFixture(t)
	return controlFixtureOn(t, svc, base, files)
}

func controlFixtureOn(t *testing.T, svc *Service, base Baseline, files map[string]string) *controlFixture {
	t.Helper()
	admin, _ := testutil.OpenMigrated(t)
	f := &controlFixture{svc: svc, forge: svc.Forge.(*publish.Memory), admin: admin, files: files, base: base}
	f.ops = f.operatorService(t, svc.Forge)
	operator, err := NewOperator("ops-alice")
	if err != nil {
		t.Fatal(err)
	}
	if f.control, err = NewControl(f.ops, operator); err != nil {
		t.Fatal(err)
	}
	return f
}

// operatorService is the same release service on the operator database role.
func (f *controlFixture) operatorService(t *testing.T, forge publish.Forge) *Service {
	t.Helper()
	db := testutil.OpenOperator(t)
	ops := *f.svc
	ops.hooks = testHooks{}
	ops.DB, ops.Forge = db, forge
	ops.Index = index.New(db)
	return &ops
}

// useForge swaps the forge seen by both the worker and the operator service.
func (f *controlFixture) useForge(forge publish.Forge) {
	f.svc.Forge, f.ops.Forge = forge, forge
}

// restart models a worker process restart: a new connection pool and no
// in-memory state, against the same database.
func (f *controlFixture) restart(t *testing.T) *Service {
	t.Helper()
	db, err := postgres.Open(context.Background(), testutil.AppDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	next := *f.svc
	next.hooks = testHooks{}
	next.DB = db
	next.Index = index.New(db)
	f.svc = &next
	return f.svc
}

func (f *controlFixture) req(generation int64, reason, sha string) ControlRequest {
	return ControlRequest{ExpectedGeneration: new(generation), Reason: reason, SHA: sha}
}

func (f *controlFixture) baseline(t *testing.T) Baseline {
	t.Helper()
	base, err := f.svc.Baseline(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return base
}

// publish commits a mutated tree to the fixture forge and runs the normal
// queue until the workspace has promoted it.
func (f *controlFixture) publish(t *testing.T, mutate func(map[string]string)) Baseline {
	t.Helper()
	ctx := t.Context()
	files := f.forge.Files()
	mutate(files)
	head := f.forge.HumanCommit(files)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("publish %s: done=%t err=%v", head, done, err)
	}
	base := f.baseline(t)
	if base.SHA != head {
		t.Fatalf("active %s, want %s", base.SHA, head)
	}
	return base
}

func blueAlpha(files map[string]string) {
	files["alpha.md"] = strings.ReplaceAll(files["alpha.md"], "`teal`", "`blue`")
}

func blueBeta(files map[string]string) {
	files["beta.md"] = strings.ReplaceAll(files["beta.md"], "`teal`", "`blue`")
}

func (f *controlFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, append([]any{f.svc.Workspace}, args...)...).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// verifyAudit checks the hash chain from the runtime role.
func (f *controlFixture) verifyAudit(t *testing.T) {
	t.Helper()
	err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return audit.Verify(ctx, tx, f.svc.Workspace)
	})
	if err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}

// 25-A: rollback from B to A, push B and C, restart the worker. A stays active
// while held and the generation increments on the control actions only.
func Test25ARollbackSurvivesRestartAndHeadAdvance(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	shaA := f.base.SHA
	b := f.publish(t, blueAlpha)
	res, err := f.control.Rollback(ctx, f.req(b.Generation, "bad-release", shaA))
	if err != nil {
		t.Fatal(err)
	}
	rolled := f.baseline(t)
	if rolled.SHA != shaA || rolled.ReleaseID != f.base.ReleaseID || !rolled.Held || rolled.Generation != b.Generation+2 ||
		res.Generation != rolled.Generation || res.ActiveSHA != shaA {
		t.Fatalf("after rollback %+v result %+v (B at %+v)", rolled, res, b)
	}
	if hits, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline protocol", "", 3); err != nil || len(hits) == 0 || hits[0].Revision != shaA {
		t.Fatalf("served %+v %v", hits, err)
	}
	if item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", ""); err != nil || !strings.Contains(item.Body, "teal") || item.Revision != shaA {
		t.Fatalf("active alpha %+v %v", item, err)
	}
	promotedBefore := f.count(t, `SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND state='promoted'`)

	// Git moves on. The worker restarts and every trigger is evaluated.
	files := f.forge.Files()
	f.forge.HumanCommit(files)
	blueBeta(files)
	f.forge.HumanCommit(files)
	worker := f.restart(t)
	for _, trigger := range []string{"push", "reconcile", "operator", "bootstrap"} {
		if _, err := worker.RequestRelease(ctx, Request{Trigger: trigger}); err != nil {
			t.Fatal(err)
		}
	}
	for {
		done, err := worker.Process(ctx)
		if !done {
			break
		}
		if err != nil && !errors.Is(err, ErrHeld) {
			t.Fatalf("held worker: %v", err)
		}
	}
	if again := f.baseline(t); again != rolled {
		t.Fatalf("pointer moved while held: %+v, want %+v", again, rolled)
	}
	if n := f.count(t, `SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND state='promoted'`); n != promotedBefore {
		t.Fatalf("promoted operations %d, want %d", n, promotedBefore)
	}
	if item, err := worker.Index.Get(ctx, worker.Workspace, "kb://release/beta", ""); err != nil || !strings.Contains(item.Body, "teal") {
		t.Fatalf("beta after restart %+v %v", item, err)
	}
	// Both indexes are preserved. B is superseded by A and is not readable.
	if n := f.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2 AND superseded_by=$3`, b.SHA, shaA); n == 0 {
		t.Fatal("rolled-back release rows were not preserved as superseded")
	}
	if n := f.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2 AND coalesce(superseded_by,'')=''`, shaA); n == 0 {
		t.Fatal("target release rows were not reactivated")
	}
	if _, err := worker.Index.Get(ctx, worker.Workspace, "kb://release/alpha", b.SHA); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("rolled-back revision readable: %v", err)
	}
	var kinds []string
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT kind||':'||outcome FROM publication_control_events WHERE workspace_id=$1 ORDER BY seq`, f.svc.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind string
			if err := rows.Scan(&kind); err != nil {
				return err
			}
			kinds = append(kinds, kind)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(kinds, ",") != "hold:applied,rollback:applied" {
		t.Fatalf("control events %v", kinds)
	}
	f.verifyAudit(t)
}

// 25-B: a promotion paused at its compare-and-swap loses to a hold, and to a
// rollback. A stale candidate cannot overwrite the rollback even if the hold
// is lifted out of band.
func Test25BPausedPromotionLosesToHoldAndRollback(t *testing.T) {
	for _, action := range []string{"hold", "rollback"} {
		t.Run(action, func(t *testing.T) {
			f := newControlFixture(t)
			ctx := context.Background()
			shaA := f.base.SHA
			current := f.base
			if action == "rollback" {
				current = f.publish(t, blueAlpha)
			}
			// Stage a valid candidate for a new head under the current generation.
			files := f.forge.Files()
			blueBeta(files)
			head := f.forge.HumanCommit(files)
			if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
				t.Fatal(err)
			}
			op, err := f.svc.claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := f.svc.evaluate(ctx, op, "", current, head, files)
			if err != nil {
				t.Fatal(err)
			}
			paused, release := make(chan struct{}), make(chan struct{})
			f.svc.hooks.beforePromoteCAS = func() {
				close(paused)
				<-release
			}
			result := make(chan error, 1)
			go func() {
				_, err := f.svc.promote(ctx, op, receipt.CandidateID, current.Generation)
				result <- err
			}()
			<-paused
			var controlErr error
			if action == "hold" {
				_, controlErr = f.control.Hold(ctx, ControlRequest{Reason: "incident", ExpectedGeneration: new(current.Generation)})
			} else {
				_, controlErr = f.control.Rollback(ctx, f.req(current.Generation, "bad-release", shaA))
			}
			if controlErr != nil {
				t.Fatal(controlErr)
			}
			close(release)
			if err := <-result; !errors.Is(err, ErrHeld) {
				t.Fatalf("paused promotion: %v", err)
			}
			after := f.baseline(t)
			wantSHA := current.SHA
			if action == "rollback" {
				wantSHA = shaA
			}
			if after.SHA != wantSHA || !after.Held || after.Generation <= current.Generation {
				t.Fatalf("control did not win: %+v (was %+v)", after, current)
			}
			// Even with the hold lifted outside the control plane, the old
			// generation cannot be promoted.
			if err := f.admin.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, f.svc.Workspace)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.svc.hooks = testHooks{}
			if _, err := f.svc.promote(ctx, operation{}, receipt.CandidateID, current.Generation); !errors.Is(err, ErrStale) {
				t.Fatalf("stale candidate: %v", err)
			}
			if final := f.baseline(t); final.SHA != wantSHA {
				t.Fatalf("stale promotion changed the pointer: %+v", final)
			}
		})
	}
}

// 25-B: concurrent promotions and a hold serialise on the workspace row. The
// promotion count and the hold are consistent with one total order.
func Test25BConcurrentPromotionsAndHoldSerialise(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	files := f.forge.Files()
	blueAlpha(files)
	head := f.forge.HumanCommit(files)
	var candidates []string
	for range 4 {
		if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
			t.Fatal(err)
		}
		op, err := f.svc.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := f.svc.evaluate(ctx, op, "", f.base, head, files)
		if err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, receipt.CandidateID)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]error, len(candidates))
	for i, id := range candidates {
		wg.Go(func() {
			<-start
			_, results[i] = f.svc.promote(ctx, operation{}, id, f.base.Generation)
		})
	}
	var holdErr error
	wg.Go(func() {
		<-start
		_, holdErr = f.control.Hold(ctx, ControlRequest{Reason: "incident"})
	})
	close(start)
	wg.Wait()
	if holdErr != nil {
		t.Fatal(holdErr)
	}
	promoted := 0
	for _, err := range results {
		switch {
		case err == nil:
			promoted++
		case errors.Is(err, ErrHeld), errors.Is(err, ErrStale):
		default:
			t.Fatalf("unexpected promotion error: %v", err)
		}
	}
	final := f.baseline(t)
	if promoted > 1 || !final.Held || final.Generation != f.base.Generation+int64(promoted)+1 {
		t.Fatalf("promoted=%d final=%+v base=%+v", promoted, final, f.base)
	}
	if (promoted == 1) != (final.SHA == head) {
		t.Fatalf("pointer %s inconsistent with %d promotions", final.SHA, promoted)
	}
}

// withheld is what the release receipt of a commit says it left out.
func (f *controlFixture) withheld(t *testing.T, sha string) []Withheld {
	t.Helper()
	base := f.baseline(t)
	if base.SHA != sha {
		t.Fatalf("active %s, want %s", base.SHA, sha)
	}
	out, err := f.svc.withheldOf(t.Context(), base.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
