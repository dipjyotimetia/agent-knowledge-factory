package index_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Servable uses the reads' own predicate: no pointer, a pointer without its
// release row, and a release marked retrieval-unavailable are not servable.
func TestServableFollowsTheReadPredicate(t *testing.T) {
	_, app, ws := snapWorkspace(t)
	ctx := context.Background()
	fixture := index.NewFixture(t, app)
	strict := index.New(app)
	check := func(svc *index.Service, workspace string, want bool) {
		t.Helper()
		got, err := svc.Published().Servable(ctx, workspace)
		if err != nil || got != want {
			t.Fatalf("servable(%s) = %v, %v; want %v", workspace, got, err, want)
		}
	}
	check(fixture, ws, false)
	check(fixture, "no-such-workspace", false)
	if err := fixture.Reindex(ctx, ws, "sha-a", snapTree(t, map[string]string{"a.md": snapPage("Ledger", "Retry twice.")})); err != nil {
		t.Fatal(err)
	}
	check(fixture, ws, true)
	// Outside fixtures the pointer needs its release row, which a bare
	// reindex does not create.
	check(strict, ws, false)
	admin, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `UPDATE workspaces SET retrieval_unavailable = true WHERE id = $1`, ws); err != nil {
		t.Fatal(err)
	}
	check(fixture, ws, false)
}
