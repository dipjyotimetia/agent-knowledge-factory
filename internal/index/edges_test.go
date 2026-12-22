package index_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// edgeTree is a two-page tree whose first page links to the second.
func edgeTree(t *testing.T, title string) string {
	t.Helper()
	return snapTree(t, map[string]string{
		"a.md": snapPage(title, "The ledger rule is in [b](b.md)."),
		"b.md": snapPage("Ledger b", "Retry the ledger twice."),
	})
}

// edgesOf counts the edges of a revision as db sees them in workspace ws.
func edgesOf(t *testing.T, db *postgres.DB, ws, sha string) int {
	t.Helper()
	var n int
	if err := db.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_edges e
			JOIN knowledge_items ki ON (ki.workspace_id, ki.id) = (e.workspace_id, e.knowledge_item_id)
			WHERE e.workspace_id = $1 AND ki.git_sha = $2`, ws, sha).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// Edges are written with the items of a revision and live and die with them:
// a staged revision has its own, promotion keeps both (the old one is the
// rollback target), a rollback serves the old revision's edges again, and
// dropping a stage removes its edges by cascade.
func TestEdgesFollowStagingPromotionAndRollback(t *testing.T) {
	_, app, ws := snapWorkspace(t)
	ctx := context.Background()
	svc := index.NewFixture(t, app)
	if err := svc.Reindex(ctx, ws, "sha-a", edgeTree(t, "Ledger a")); err != nil {
		t.Fatal(err)
	}
	if n := edgesOf(t, app, ws, "sha-a"); n != 1 {
		t.Fatalf("sha-a edges = %d", n)
	}
	var kind, target, section string
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT e.kind, e.target_uri, e.section_id FROM knowledge_edges e
			JOIN knowledge_items ki ON (ki.workspace_id, ki.id) = (e.workspace_id, e.knowledge_item_id)
			WHERE e.workspace_id=$1 AND ki.git_sha='sha-a' AND ki.uri='kb://snap/a'`, ws).Scan(&kind, &target, &section)
	}); err != nil || kind != "links-to" || target != "kb://snap/b" || section == "" {
		t.Fatalf("edge %s %s %s %v", kind, target, section, err)
	}
	if err := svc.Stage(ctx, ws, "sha-b", edgeTree(t, "Ledger a2")); err != nil {
		t.Fatal(err)
	}
	if err := svc.Promote(ctx, ws, "sha-b"); err != nil {
		t.Fatal(err)
	}
	if a, b := edgesOf(t, app, ws, "sha-a"), edgesOf(t, app, ws, "sha-b"); a != 1 || b != 1 {
		t.Fatalf("after promotion a=%d b=%d", a, b)
	}
	// Rollback moves the pointer back; the old revision's edges are still there.
	if err := svc.Promote(ctx, ws, "sha-a"); err != nil {
		t.Fatal(err)
	}
	if err := svc.DropStage(ctx, ws, "sha-b"); err != nil {
		t.Fatal(err)
	}
	if a, b := edgesOf(t, app, ws, "sha-a"), edgesOf(t, app, ws, "sha-b"); a != 1 || b != 0 {
		t.Fatalf("after rollback and drop a=%d b=%d", a, b)
	}
}

// A private candidate gets its own edges when it is staged, so the release
// gate expands candidate and baseline the same way. Promotion renames the
// candidate's item rows to the release SHA (publication.installIndex) and
// the edges follow the rows. Dropping a candidate removes them.
func TestCandidateEdgesAreStagedPromotedAndDropped(t *testing.T) {
	admin, app, ws := snapWorkspace(t)
	ctx := context.Background()
	svc := index.NewFixture(t, app)
	stage := func() string {
		id := uuid.NewString()
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO publication_candidates(workspace_id,id,tree_digest) VALUES ($1,$2,'fixture')`, ws, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.StageCandidate(ctx, ws, id, "", edgeTree(t, "Ledger candidate")); err != nil {
			t.Fatal(err)
		}
		if n := edgesOf(t, app, ws, "candidate:"+id); n != 1 {
			t.Fatalf("candidate edges = %d", n)
		}
		return id
	}
	dropped := stage()
	if err := svc.DropCandidate(ctx, ws, dropped); err != nil {
		t.Fatal(err)
	}
	if n := edgesOf(t, admin, ws, "candidate:"+dropped); n != 0 {
		t.Fatalf("dropped candidate kept %d edges", n)
	}
	kept := stage()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, table := range []string{"knowledge_items", "knowledge_search_index"} {
			if _, err := tx.Exec(ctx, `UPDATE `+table+` SET git_sha='sha-c' WHERE workspace_id=$1 AND git_sha=$2`, ws, "candidate:"+kept); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := edgesOf(t, app, ws, "sha-c"); n != 1 {
		t.Fatalf("promoted candidate edges = %d", n)
	}
}

// knowledge_edges is a forced-RLS tenant table: the app role sees only the
// edges of the workspace it is bound to and cannot write into another.
func TestEdgesAreWorkspaceIsolated(t *testing.T) {
	admin, app, ws := snapWorkspace(t)
	ctx := context.Background()
	other := "snap-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	svc := index.NewFixture(t, app)
	if err := svc.Reindex(ctx, ws, "sha-a", edgeTree(t, "Ledger a")); err != nil {
		t.Fatal(err)
	}
	var visible int
	if err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_edges`).Scan(&visible)
	}); err != nil || visible != 0 {
		t.Fatalf("another workspace sees %d edges: %v", visible, err)
	}
	err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_edges(workspace_id,knowledge_item_id,ordinal,kind,target_uri)
			SELECT $1, gen_random_uuid(), 0, 'links-to', 'kb://x'`, ws)
		return err
	})
	if err == nil {
		t.Fatal("the app role wrote an edge into another workspace")
	}
	if n := edgesOf(t, admin, ws, "sha-a"); n != 1 {
		t.Fatalf("edges = %d", n)
	}
}

func neighbourQuery(seeds ...string) index.SectionQuery {
	q := ledgerQuery()
	q.Mode, q.URIs, q.Kinds = "neighbours", seeds, []string{"links-to", "implements", "reads", "shares-entity", "supersedes"}
	return q
}

// A neighbours read follows the seed's edges to items of the same revision
// and says how it got there. It never returns the seed itself.
func TestNeighbourReadFollowsEdges(t *testing.T) {
	_, app, ws := snapWorkspace(t)
	ctx := context.Background()
	svc := index.NewFixture(t, app)
	if err := svc.Reindex(ctx, ws, "sha-a", edgeTree(t, "Ledger a")); err != nil {
		t.Fatal(err)
	}
	pool, err := svc.Published().SectionPool(ctx, ws, "", neighbourQuery("kb://snap/a"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Hits) != 1 || pool.Hits[0].URI != "kb://snap/b" || len(pool.Hits[0].Via) != 1 {
		t.Fatalf("pool = %+v", pool.Hits)
	}
	via := pool.Hits[0].Via[0]
	if via.Seed != "kb://snap/a" || via.SeedSection == "" || len(via.Kinds) != 1 || via.Kinds[0] != "links-to" {
		t.Fatalf("via = %+v", via)
	}
	// Supersedes is never followed, and a kind not asked for is not either.
	q := neighbourQuery("kb://snap/a")
	q.Kinds = []string{"supersedes", "reads"}
	if pool, err := svc.Published().SectionPool(ctx, ws, "", q); err != nil || len(pool.Hits) != 0 {
		t.Fatalf("unasked kinds followed: %+v %v", pool.Hits, err)
	}
	// b links back to a, its own seed: a cycle adds nothing at depth 2.
	q = neighbourQuery("kb://snap/a")
	q.Depth = 2
	if pool, err := svc.Published().SectionPool(ctx, ws, "", q); err != nil || len(pool.Hits) != 1 || pool.Hits[0].URI != "kb://snap/b" {
		t.Fatalf("depth 2 with a cycle: %+v %v", pool.Hits, err)
	}
}

// A neighbours read is answered from one snapshot like every section read: a
// promotion that commits during it is not seen, and the next read with the
// old session fails with revision_changed.
func TestNeighbourReadIsOneSnapshotWhilePointerMoves(t *testing.T) {
	_, app, ws := snapWorkspace(t)
	ctx := context.Background()
	svc := index.NewFixture(t, app)
	if err := svc.Reindex(ctx, ws, "sha-a", edgeTree(t, "Ledger a")); err != nil {
		t.Fatal(err)
	}
	mover := index.NewFixture(t, app)
	if err := mover.Stage(ctx, ws, "sha-b", snapTree(t, map[string]string{
		"a.md": snapPage("Ledger a2", "The ledger rule is in [c](c.md)."),
		"c.md": snapPage("Ledger c", "Retry the ledger once."),
	})); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	var promoteErr error
	index.SetAfterEnter(svc, func() {
		once.Do(func() { promoteErr = mover.Promote(ctx, ws, "sha-b") })
	})
	pool, err := svc.Published().SectionPool(ctx, ws, "sha:sha-a", neighbourQuery("kb://snap/a"))
	if err != nil || promoteErr != nil {
		t.Fatalf("pinned neighbour read: %v %v", err, promoteErr)
	}
	if pool.Release.SHA != "sha-a" || len(pool.Hits) != 1 || pool.Hits[0].URI != "kb://snap/b" || pool.Hits[0].Revision != "sha-a" {
		t.Fatalf("a pinned neighbour read mixed releases: %+v", pool)
	}
	index.SetAfterEnter(svc, nil)
	if _, err := svc.Published().SectionPool(ctx, ws, "sha:sha-a", neighbourQuery("kb://snap/a")); !errors.Is(err, index.ErrRevisionChanged) {
		t.Fatalf("a stale session after the move: %v", err)
	}
	fresh, err := svc.Published().SectionPool(ctx, ws, "", neighbourQuery("kb://snap/a"))
	if err != nil || len(fresh.Hits) != 1 || fresh.Hits[0].URI != "kb://snap/c" || fresh.Hits[0].Revision != "sha-b" {
		t.Fatalf("fresh read = %+v %v", fresh.Hits, err)
	}
}
