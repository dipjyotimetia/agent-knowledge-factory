package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBacklogCountsQueuedWorkUnderRowLevelSecurity(t *testing.T) {
	installer, app := migratedPair(t)
	ctx := t.Context()
	a, b := "backlog-"+uuid.NewString()[:8], "backlog-"+uuid.NewString()[:8]
	for _, id := range []string{a, b} {
		if err := installer.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id, KnowledgeRepo: "o/r"}); err != nil {
			t.Fatal(err)
		}
	}
	empty, err := app.Backlog(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if empty.QueuedInvestigations+empty.PendingPublications+empty.PendingSourceSyncs != 0 || empty.OldestPublication != 0 || empty.CountCap == 0 {
		t.Fatalf("empty backlog = %+v", empty)
	}
	admin, err := pgxpool.New(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	// Two pending operations in workspace a, one finished; the oldest waits a minute.
	for _, op := range []struct {
		state string
		age   string
	}{{"queued", "60 seconds"}, {"validating", "1 second"}, {"promoted", "1 hour"}} {
		if _, err := admin.Exec(ctx, `INSERT INTO publication_operations (workspace_id, id, trigger, repository, branch, state, created_at)
			VALUES ($1, $2, 'operator', 'o/r', 'main', $3, now() - $4::interval)`, a, uuid.New(), op.state, op.age); err != nil {
			t.Fatal(err)
		}
	}
	got, err := app.Backlog(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if got.PendingPublications != 2 || got.OldestPublication < 59*time.Second || got.OldestPublication > 5*time.Minute {
		t.Fatalf("backlog a = %+v", got)
	}
	// Workspace b sees none of a's work.
	other, err := app.Backlog(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if other.PendingPublications != 0 {
		t.Fatalf("backlog b = %+v", other)
	}
	if _, err := app.Backlog(context.Background(), "no-such-workspace"); err != nil {
		t.Fatalf("unknown workspace: %v", err)
	}
}
