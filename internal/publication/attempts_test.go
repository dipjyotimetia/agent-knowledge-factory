package publication

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type downForge struct{ *publish.Memory }

func (downForge) Resolve(context.Context) (publish.Identity, string, error) {
	return publish.Identity{}, "", errors.New("temporary github outage")
}

func TestPublicationRetryStopsAfterThreeAttempts(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "retry-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	base := publish.NewMemory(strings.Repeat("a", 40), map[string]string{"index.md": "x"})
	identity, _, err := base.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: app, Forge: downForge{Memory: base}, Workspace: ws, Identity: identity, MaxAttempts: 3}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: "retry-1"}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		ok, err := svc.Process(ctx)
		if !ok || err == nil || !strings.Contains(err.Error(), "temporary") {
			t.Fatalf("attempt %d: ok=%v err=%v", attempt, ok, err)
		}
		state, attempts, available, reason := publicationRow(t, app, ws)
		if attempts != attempt {
			t.Fatalf("attempts = %d, want %d", attempts, attempt)
		}
		if attempt < 3 {
			if state != "queued" || reason != "transient-error" {
				t.Fatalf("attempt %d state=%s reason=%s", attempt, state, reason)
			}
			wait := time.Until(available)
			floor := 15*time.Second*time.Duration(int(1)<<(attempt-1)) - 5*time.Second
			if wait < floor {
				t.Fatalf("attempt %d backoff %s, floor %s", attempt, wait, floor)
			}
			if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE publication_operations SET available_at=now()-interval '1 second' WHERE workspace_id=$1`, ws)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if state != "rejected" || reason != "retry-exhausted" {
			t.Fatalf("final state=%s reason=%s", state, reason)
		}
	}
	ok, err := svc.Process(ctx)
	if ok || err != nil {
		t.Fatalf("exhausted operation was claimed again: ok=%v err=%v", ok, err)
	}
}

func publicationRow(t *testing.T, app *postgres.DB, ws string) (state string, attempts int, available time.Time, reason string) {
	t.Helper()
	err := app.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT state, attempts, available_at FROM publication_operations WHERE workspace_id=$1`, ws).
			Scan(&state, &attempts, &available); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT details::jsonb->>'reason' FROM audit_events WHERE workspace_id=$1 AND object_type='publication' ORDER BY chain_seq DESC LIMIT 1`, ws).Scan(&reason)
	})
	if err != nil {
		t.Fatal(err)
	}
	return state, attempts, available, reason
}

type staleForge struct{ *publish.Memory }

func (staleForge) Resolve(context.Context) (publish.Identity, string, error) {
	return publish.Identity{}, "", publish.ErrStaleBase
}

func TestStaleReclaimsCountTowardExhaustion(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "stale-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	base := publish.NewMemory(strings.Repeat("a", 40), map[string]string{"index.md": "x"})
	identity, _, err := base.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: app, Forge: staleForge{Memory: base}, Workspace: ws, Identity: identity, MaxAttempts: 2}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: "stale-1"}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if ok, _ := svc.Process(ctx); !ok {
			t.Fatalf("attempt %d was not claimed", attempt)
		}
		state, _, _, reason := publicationRow(t, app, ws)
		want, wantReason := "queued", "baseline-or-head-advanced"
		if attempt == 2 {
			want, wantReason = "rejected", "retry-exhausted"
		}
		if state != want || reason != wantReason {
			t.Fatalf("attempt %d state=%s reason=%s", attempt, state, reason)
		}
		if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE publication_operations SET available_at=now()-interval '1 second' WHERE workspace_id=$1`, ws)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}
