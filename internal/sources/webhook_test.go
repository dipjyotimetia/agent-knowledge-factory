package sources_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
)

func TestWebhookReplayAndRouting(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(3)
	f.commit(a, map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", a)
	src := trackedGitHub(f, "kb")
	src.WebhookSecretRef = "env:SOURCE_HOOK"
	other := src
	other.ID = "other"
	other.Repo = "other-docs"
	s := r.syncer([]config.Source{src, other})
	if res := mustSync(t, s, "kb"); res.Outcome != "complete" {
		t.Fatalf("sync: %+v", res)
	}
	if due, err := s.Due(context.Background(), "kb"); err != nil || due {
		t.Fatalf("a fresh scan is still due: %v %v", due, err)
	}
	if n := r.count(`SELECT count(*) FROM source_connections WHERE workspace_id=$1 AND webhook_secret_ref='env:SOURCE_HOOK'`); n != 2 {
		t.Fatalf("secret refs stored = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM source_connections WHERE workspace_id=$1 AND credential_ref LIKE '%hook-secret%' OR webhook_secret_ref LIKE '%hook-secret%'`); n != 0 {
		t.Fatal("the webhook secret was stored")
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ing := sources.WebhookIngest{DB: r.app, Now: func() time.Time { return now }, Lookup: func(k string) string {
		if k == "SOURCE_HOOK" {
			return "hook-secret"
		}
		return ""
	}}
	body := []byte(`{"kind":"upsert","locations":["github://acme/docs/docs/a.md"]}`)
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := sources.SignEvent("hook-secret", ts, body)
	req := httptest.NewRequest(http.MethodPost, "/v1/sources/kb/events", strings.NewReader(string(body)))
	req.Header.Set("X-AKF-Workspace", r.ws)
	req.Header.Set("X-AKF-Timestamp", ts)
	req.Header.Set("X-AKF-Signature-256", sig)
	rr := httptest.NewRecorder()
	(&api.Server{SourceEvents: &ing}).Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted || !strings.Contains(rr.Body.String(), `"accepted"`) {
		t.Fatalf("http accept: %d %s", rr.Code, rr.Body.String())
	}
	againReq := httptest.NewRequest(http.MethodPost, "/v1/sources/kb/events", strings.NewReader(string(body)))
	againReq.Header = req.Header
	againRR := httptest.NewRecorder()
	(&api.Server{SourceEvents: &ing}).Handler().ServeHTTP(againRR, againReq)
	if againRR.Code != http.StatusOK || !strings.Contains(againRR.Body.String(), `"duplicate"`) {
		t.Fatalf("http replay: %d %s", againRR.Code, againRR.Body.String())
	}
	if n := r.count(`SELECT count(*) FROM source_sync_requests WHERE workspace_id=$1 AND source_id='kb' AND state='pending'`); n != 1 {
		t.Fatalf("pending requests = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM source_sync_requests WHERE workspace_id=$1 AND source_id='other'`); n != 0 {
		t.Fatal("event for kb enqueued other")
	}
	due, err := s.Due(context.Background(), "kb")
	if err != nil || !due {
		t.Fatalf("pending webhook did not make the source due: %v %v", due, err)
	}
	stale := strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)
	if _, err := ing.Accept(context.Background(), r.ws, "kb", stale, sources.SignEvent("hook-secret", stale, body), body); err == nil {
		t.Fatal("old timestamp was accepted")
	}
	// The same body under a fresh signed timestamp is a new event, not a
	// permanent duplicate.
	later := now.Add(time.Second)
	ing2 := sources.WebhookIngest{DB: r.app, Now: func() time.Time { return later }, Lookup: ing.Lookup}
	ts2 := strconv.FormatInt(later.Unix(), 10)
	if res, err := ing2.Accept(context.Background(), r.ws, "kb", ts2, sources.SignEvent("hook-secret", ts2, body), body); err != nil || res.Status != "accepted" {
		t.Fatalf("repeated identical event under a new timestamp: %+v %v", res, err)
	}
	if _, err := ing.Accept(context.Background(), r.ws, "kb", ts, sources.SignEvent("other-secret", ts, body), body); err == nil {
		t.Fatal("wrong secret was accepted")
	}
	if _, err := ing.Accept(context.Background(), r.ws, "missing", ts, sig, body); err == nil {
		t.Fatal("unknown source was accepted")
	}
	outside := []byte(`{"kind":"upsert","locations":["github://acme/docs/secret/a.md"]}`)
	if _, err := ing.Accept(context.Background(), r.ws, "kb", ts, sources.SignEvent("hook-secret", ts, outside), outside); err == nil {
		t.Fatal("location outside the allowlist was accepted")
	}
	if n := r.count(`SELECT count(*) FROM source_connections t WHERE workspace_id=$1 AND t::text LIKE '%hook-secret%'`); n != 0 {
		t.Fatal("secret landed in the registry")
	}
}
