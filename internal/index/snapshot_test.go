package index_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func snapTree(t *testing.T, pages map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	pages["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://snap\n---\n# Index\n"
	for name, body := range pages {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func snapPage(title, body string) string {
	return fmt.Sprintf("---\ntype: Note\ntitle: %s\nstatus: stable\n---\n\n## Rule\n\n%s\n", title, body)
}

func ledgerQuery() index.SectionQuery {
	return index.SectionQuery{Text: "ledger retry", Tsquery: "ledger | retry", Terms: []string{"ledger", "retry"}, Pool: 50}
}

func snapWorkspace(t *testing.T) (*postgres.DB, *postgres.DB, string) {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "snap-" + uuid.NewString()
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	return admin, app, ws
}

// A search completes while a candidate is being staged. Staging used to hold a
// lock on the workspace pointer row for its whole bulk insert, and every read
// share-locked that row, so a search waited for staging to commit (ADR 0018).
func TestSearchCompletesWhileCandidateStages(t *testing.T) {
	admin, app, ws := snapWorkspace(t)
	ctx := context.Background()
	svc := index.NewFixture(t, app)
	if err := svc.Reindex(ctx, ws, "sha-a", snapTree(t, map[string]string{"a.md": snapPage("Ledger alpha", "The ledger rule says retry twice.")})); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO publication_candidates(workspace_id,id,tree_digest) VALUES ($1,$2,'fixture')`, ws, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stager := index.NewFixture(t, app)
	staged, release := make(chan struct{}), make(chan struct{})
	index.SetBeforeStageCommit(stager, func() {
		close(staged)
		<-release
	})
	done := make(chan error, 1)
	go func() {
		_, err := stager.StageCandidate(ctx, ws, id, "", snapTree(t, map[string]string{"b.md": snapPage("Ledger candidate", "The candidate ledger rule says retry never.")}))
		done <- err
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	select {
	case <-staged:
	case err := <-done:
		t.Fatalf("staging finished before the hook: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("staging did not reach the hook")
	}
	// The candidate's rows are inserted and uncommitted, and its transaction
	// is open. Searches and gets must not wait for it.
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	pool, err := svc.Published().SectionPool(readCtx, ws, "", ledgerQuery())
	if err != nil {
		t.Fatalf("section search waited for staging: %v", err)
	}
	if len(pool.Hits) == 0 || pool.Release.SHA != "sha-a" {
		t.Fatalf("pool = %+v", pool)
	}
	for _, h := range pool.Hits {
		if h.Revision != "sha-a" || h.Title == "Ledger candidate" {
			t.Fatalf("a staging candidate leaked into a published read: %+v", h)
		}
	}
	hits, _, err := svc.Published().SearchFiltered(readCtx, ws, "ledger", index.Filter{}, 5, "")
	if err != nil || len(hits) == 0 {
		t.Fatalf("item search waited for staging: %+v %v", hits, err)
	}
	// A pointer move does not wait for staging either: promotion locks the
	// pointer row, staging no longer does.
	var locked string
	if err := app.WithWorkspace(readCtx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, ws).Scan(&locked)
	}); err != nil {
		t.Fatalf("the pointer row is locked by staging: %v", err)
	}
	close(release)
	released = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A pinned read is answered from one snapshot. A promotion that commits while
// the read is running neither waits for it nor shows up in it: the read
// returns the release it checked, with that release's rows only, and the next
// read with the old session fails with revision_changed (section retrieval).
func TestPinnedReadIsOneSnapshotWhilePointerMoves(t *testing.T) {
	_, app, ws := snapWorkspace(t)
	ctx := context.Background()
	svc := index.NewFixture(t, app)
	if err := svc.Reindex(ctx, ws, "sha-a", snapTree(t, map[string]string{"a.md": snapPage("Ledger alpha", "The ledger rule says retry twice.")})); err != nil {
		t.Fatal(err)
	}
	mover := index.NewFixture(t, app)
	if err := mover.Stage(ctx, ws, "sha-b", snapTree(t, map[string]string{"b.md": snapPage("Ledger beta", "The new ledger rule says retry once.")})); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	var promoteErr error
	promoted := false
	index.SetAfterEnter(svc, func() {
		once.Do(func() {
			done := make(chan error, 1)
			go func() { done <- mover.Promote(ctx, ws, "sha-b") }()
			select {
			case promoteErr = <-done:
				promoted = true
			case <-time.After(5 * time.Second):
			}
		})
	})
	pool, err := svc.Published().SectionPool(ctx, ws, "sha:sha-a", ledgerQuery())
	if err != nil {
		t.Fatalf("pinned read: %v", err)
	}
	if !promoted || promoteErr != nil {
		t.Fatalf("promotion waited for a read (promoted=%v): %v", promoted, promoteErr)
	}
	if pool.Release.SHA != "sha-a" || len(pool.Hits) == 0 {
		t.Fatalf("pool = %+v", pool)
	}
	for _, h := range pool.Hits {
		if h.Revision != "sha-a" || h.Title != "Ledger alpha" {
			t.Fatalf("a pinned read mixed releases: %+v", h)
		}
	}
	index.SetAfterEnter(svc, nil)
	if _, err := svc.Published().SectionPool(ctx, ws, "sha:sha-a", ledgerQuery()); !errors.Is(err, index.ErrRevisionChanged) {
		t.Fatalf("a stale session after the move: %v", err)
	}
	fresh, err := svc.Published().SectionPool(ctx, ws, "", ledgerQuery())
	if err != nil || fresh.Release.SHA != "sha-b" {
		t.Fatalf("fresh read = %+v %v", fresh.Release, err)
	}
	for _, h := range fresh.Hits {
		if h.Revision != "sha-b" {
			t.Fatalf("fresh read returned %+v", h)
		}
	}
}
