package publication

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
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
	ctx := t.Context()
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
	err := app.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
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
	ctx := t.Context()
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

// hookForge runs a hook in place of resolving the head, then fails the run.
type hookForge struct {
	*publish.Memory
	hook func(context.Context) error
}

func (f hookForge) Resolve(ctx context.Context) (publish.Identity, string, error) {
	return publish.Identity{}, "", f.hook(ctx)
}

func newAttemptService(t *testing.T, prefix string, maxAttempts int, hook func(context.Context) error) (*Service, *postgres.DB) {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := prefix + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	base := publish.NewMemory(strings.Repeat("a", 40), map[string]string{"index.md": "x"})
	identity, _, err := base.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: app, Forge: hookForge{Memory: base, hook: hook}, Workspace: ws, Identity: identity, MaxAttempts: maxAttempts}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: prefix + "1"}); err != nil {
		t.Fatal(err)
	}
	return svc, admin
}

// A run that hits its deadline still records its retry and, once attempts are
// exhausted, its rejection: the terminal write does not use the dead context.
func TestDeadlineRunRecordsItsResult(t *testing.T) {
	waitForDeadline := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	for _, tc := range []struct {
		max           int
		state, reason string
	}{{2, "queued", "transient-error"}, {1, "rejected", "retry-exhausted"}} {
		svc, _ := newAttemptService(t, "deadline-", tc.max, waitForDeadline)
		run, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		ok, err := svc.Process(run)
		cancel()
		if !ok || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("max %d: ok=%v err=%v", tc.max, ok, err)
		}
		state, attempts, _, reason := publicationRow(t, svc.DB, svc.Workspace)
		if state != tc.state || reason != tc.reason || attempts != 1 {
			t.Fatalf("max %d: state=%s reason=%s attempts=%d", tc.max, state, reason, attempts)
		}
	}
}

// A run cut short by worker shutdown (the caller's context cancelled) goes
// back to the queue without spending an attempt, even on its last one.
func TestShutdownRunIsRequeuedWithoutSpendingAnAttempt(t *testing.T) {
	waitForCancel := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	for _, maxAttempts := range []int{2, 1} {
		svc, _ := newAttemptService(t, "shutdown-", maxAttempts, waitForCancel)
		run, cancel := context.WithCancel(t.Context())
		time.AfterFunc(200*time.Millisecond, cancel)
		ok, err := svc.Process(run)
		cancel()
		if !ok || !errors.Is(err, context.Canceled) {
			t.Fatalf("max %d: ok=%v err=%v", maxAttempts, ok, err)
		}
		state, attempts, _, reason := publicationRow(t, svc.DB, svc.Workspace)
		if state != "queued" || reason != "worker-shutdown" || attempts != 0 {
			t.Fatalf("max %d: state=%s reason=%s attempts=%d", maxAttempts, state, reason, attempts)
		}
	}
}

// When the lease lapsed but no other worker reclaimed the operation, the
// retry-exhausted rejection still commits. When another worker did reclaim it
// (the lease token moved on), the stale worker's write is refused.
func TestTerminalWriteIsFencedByLeaseTokenNotExpiry(t *testing.T) {
	var admin *postgres.DB
	var ws string
	tamper := func(query, msg string) func(context.Context) error {
		return func(context.Context) error {
			if err := admin.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, query, ws)
				return err
			}); err != nil {
				return err
			}
			return errors.New(msg)
		}
	}
	svc, a := newAttemptService(t, "lapsed-", 1, tamper(`UPDATE publication_operations SET lease_until=now()-interval '1 second' WHERE workspace_id=$1`,
		"temporary outage after the lease lapsed"))
	admin, ws = a, svc.Workspace
	if ok, err := svc.Process(t.Context()); !ok || err == nil || errors.Is(err, ErrStale) {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if state, _, _, reason := publicationRow(t, svc.DB, ws); state != "rejected" || reason != "retry-exhausted" {
		t.Fatalf("lapsed lease: state=%s reason=%s", state, reason)
	}

	svc, a = newAttemptService(t, "reclaimed-", 1, tamper(`UPDATE publication_operations SET lease_token=lease_token+1 WHERE workspace_id=$1`,
		"temporary outage after another worker reclaimed"))
	admin, ws = a, svc.Workspace
	if ok, err := svc.Process(t.Context()); !ok || err == nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	var state string
	if err := svc.DB.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM publication_operations WHERE workspace_id=$1`, ws).Scan(&state)
	}); err != nil {
		t.Fatal(err)
	}
	if state != "validating" {
		t.Fatalf("stale worker overwrote the newer claimant: state=%s", state)
	}
}

// An operation that ends superseded ("release already current") is counted as
// superseded, not as a promotion.
func TestSupersededOperationIsNotCountedAsPromoted(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	promoted, superseded := telemetry.PublicationOperations.Value("operator", "promoted"), telemetry.PublicationOperations.Value("operator", "superseded")
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("process: %t %v", done, err)
	}
	if got := telemetry.PublicationOperations.Value("operator", "promoted"); got != promoted {
		t.Fatalf("promoted %d -> %d", promoted, got)
	}
	if got := telemetry.PublicationOperations.Value("operator", "superseded"); got != superseded+1 {
		t.Fatalf("superseded %d -> %d", superseded, got)
	}
}
