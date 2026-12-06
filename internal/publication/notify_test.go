package publication

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A promotion writes exactly one outbox row, in the promotion transaction,
// naming the published SHA, release and generation. With notifications off
// nothing is written.
func TestPromotionWritesReleaseNotificationOutbox(t *testing.T) {
	f := newControlFixture(t)
	if n := f.count(t, `SELECT count(*) FROM release_notifications WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("outbox before any opted-in promotion: %d", n)
	}
	f.svc.NotifyReleases = true
	b := f.publish(t, blueAlpha)
	var sha, release string
	var generation int64
	if err := f.svc.DB.WithWorkspace(context.Background(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT git_sha,release_id::text,generation FROM release_notifications WHERE workspace_id=$1`,
			f.svc.Workspace).Scan(&sha, &release, &generation)
	}); err != nil {
		t.Fatal(err)
	}
	if sha != b.SHA || release != b.ReleaseID || generation != b.Generation {
		t.Fatalf("outbox %s %s %d, published %+v", sha, release, generation, b)
	}
	f.svc.NotifyReleases = false
	f.publish(t, blueBeta)
	if n := f.count(t, `SELECT count(*) FROM release_notifications WHERE workspace_id=$1`); n != 1 {
		t.Fatalf("outbox rows %d, want 1", n)
	}
}
