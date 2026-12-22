package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type fixture struct {
	t     *testing.T
	admin *postgres.DB
	app   *postgres.DB
	ws    string
}

func newFixture(t *testing.T) *fixture {
	admin, app := testutil.OpenMigrated(t)
	ws := "notify-" + uuid.NewString()
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, admin: admin, app: app, ws: ws}
}

func (f *fixture) publish(sha string, generation int64) string {
	id := uuid.NewString()
	if err := f.admin.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO release_notifications(workspace_id,id,release_id,git_sha,generation) VALUES($1,$2,$3,$4,$5)`,
			f.ws, id, uuid.NewString(), sha, generation)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) delivery(id, sub string) (state string, attempts int, reason string, next time.Time) {
	if err := f.admin.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state,attempts,last_error,next_attempt_at FROM release_notification_deliveries
            WHERE workspace_id=$1 AND notification_id=$2 AND subscriber=$3`, f.ws, id, sub).Scan(&state, &attempts, &reason, &next)
	}); err != nil {
		f.t.Fatal(err)
	}
	return state, attempts, reason, next
}

func subscriber(t *testing.T, name, raw string) Subscriber {
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return Subscriber{Name: name, URL: u, secret: []byte("s3cret")}
}

// A delivery is signed over timestamp.body, carries only release metadata and
// is sent once.
func TestDeliversSignedReleaseNotificationOnce(t *testing.T) {
	f := newFixture(t)
	sha := strings.Repeat("a", 40)
	var hits atomic.Int32
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		if Sign([]byte("s3cret"), r.Header.Get("X-AKF-Timestamp"), body) != r.Header.Get("X-AKF-Signature-256") {
			t.Errorf("signature mismatch")
		}
		if r.Header.Get("X-AKF-Event") != Event || r.Header.Get("X-AKF-Delivery") == "" {
			t.Errorf("headers %v", r.Header)
		}
		_ = json.Unmarshal(body, &got)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	d := newDeliverer(f.app, f.ws, []Subscriber{subscriber(t, "consumers", srv.URL+"/hook")}, 3, time.Second, true)
	id := f.publish(sha, 7)
	ctx := t.Context()
	if n, err := d.Tick(ctx); err != nil || n != 1 {
		t.Fatalf("tick %d %v", n, err)
	}
	if n, err := d.Tick(ctx); err != nil || n != 0 || hits.Load() != 1 {
		t.Fatalf("redelivered: %d %v hits=%d", n, err, hits.Load())
	}
	if state, attempts, _, _ := f.delivery(id, "consumers"); state != "delivered" || attempts != 1 {
		t.Fatalf("state %s attempts %d", state, attempts)
	}
	want := map[string]bool{"event": true, "notification_id": true, "workspace_id": true, "release_sha": true, "generation": true, "published_at": true, "withheld": true}
	for k := range got {
		if !want[k] {
			t.Errorf("payload carries unexpected field %q", k)
		}
	}
	if got["release_sha"] != sha || got["workspace_id"] != f.ws || got["generation"] != float64(7) || got["withheld"] != float64(0) || got["notification_id"] != id {
		t.Fatalf("payload %v", got)
	}
}

// A failing subscriber is retried with backoff and marked failed after the
// attempt limit. A redirect is not followed.
func TestFailedDeliveryBacksOffThenFails(t *testing.T) {
	f := newFixture(t)
	var followed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed.Add(1)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	d := newDeliverer(f.app, f.ws, []Subscriber{subscriber(t, "flaky", srv.URL+"/hook")}, 2, time.Second, true)
	id := f.publish(strings.Repeat("b", 40), 3)
	ctx := t.Context()
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	state, attempts, reason, next := f.delivery(id, "flaky")
	if state != "pending" || attempts != 1 || reason != "status" || time.Until(next) < 20*time.Second {
		t.Fatalf("after one failure: %s %d %s %v", state, attempts, reason, time.Until(next))
	}
	if n, _ := d.Tick(ctx); n != 0 {
		t.Fatal("a backed-off delivery was retried early")
	}
	if err := f.admin.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE release_notification_deliveries SET next_attempt_at=now() WHERE workspace_id=$1`, f.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if state, attempts, _, _ := f.delivery(id, "flaky"); state != "failed" || attempts != 2 {
		t.Fatalf("after the limit: %s %d", state, attempts)
	}
	if followed.Load() != 0 {
		t.Fatal("a redirect was followed")
	}
}

// Without the loopback allowance (production), a subscriber that resolves to
// a loopback or private address is refused at connect time.
func TestPrivateAddressIsRefused(t *testing.T) {
	f := newFixture(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	https := strings.Replace(srv.URL, "http://", "https://", 1)
	d := newDeliverer(f.app, f.ws, []Subscriber{subscriber(t, "internal", https+"/hook")}, 5, time.Second, false)
	id := f.publish(strings.Repeat("c", 40), 1)
	if _, err := d.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state, _, reason, _ := f.delivery(id, "internal"); state != "pending" || reason != "refused" || hits.Load() != 0 {
		t.Fatalf("private address: %s %s hits=%d", state, reason, hits.Load())
	}
}

func TestNewResolvesSecretReferences(t *testing.T) {
	cfg := config.Notifications{Webhooks: []config.NotificationWebhook{{Name: "a", URL: "https://hooks.example.com/x", Secret: "env:AKF_TEST_NOTIFY"}}}
	if _, err := New(nil, "ws", cfg, func(string) string { return "" }); err == nil {
		t.Fatal("an unset secret was accepted")
	}
	d, err := New(nil, "ws", cfg, func(name string) string {
		if name != "AKF_TEST_NOTIFY" {
			t.Errorf("looked up %q", name)
		}
		return "value"
	})
	if err != nil || len(d.Subscribers) != 1 || string(d.Subscribers[0].secret) != "value" || d.MaxAttempts != 10 {
		t.Fatalf("%+v %v", d, err)
	}
	// A mounted secret file works through the same resolver.
	path := filepath.Join(t.TempDir(), "notify")
	if err := os.WriteFile(path, []byte("file-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Webhooks[0].Secret = "file:" + path
	d, err = New(nil, "ws", cfg, nil)
	if err != nil || string(d.Subscribers[0].secret) != "file-value" {
		t.Fatalf("file secret: %v", err)
	}
	cfg.Webhooks[0].Secret = "oauth:AKF_TEST_NOTIFY"
	if _, err := New(nil, "ws", cfg, func(string) string { return "value" }); err == nil {
		t.Fatal("an oauth reference was accepted for a webhook secret")
	}
	if backoff(1) != 30*time.Second || backoff(2) != time.Minute || backoff(20) != time.Hour {
		t.Fatal("backoff")
	}
}

// The outbox tables force row-level security: another workspace sees nothing.
func TestOutboxIsWorkspaceIsolated(t *testing.T) {
	f := newFixture(t)
	f.publish(strings.Repeat("d", 40), 1)
	ctx := t.Context()
	var forced, seen int
	if err := f.app.WithWorkspace(ctx, "other-"+uuid.NewString(), func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('release_notifications','release_notification_deliveries')
            AND relrowsecurity AND relforcerowsecurity`).Scan(&forced); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM release_notifications`).Scan(&seen)
	}); err != nil {
		t.Fatal(err)
	}
	if forced != 2 || seen != 0 {
		t.Fatalf("forced=%d seen=%d", forced, seen)
	}
}
