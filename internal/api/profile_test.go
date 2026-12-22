package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

type releaseStub struct {
	ok  bool
	err error
}

func (s releaseStub) Servable(context.Context, string) (bool, error) { return s.ok, s.err }

type backlogStub struct {
	b   postgres.Backlog
	err error
}

func (s backlogStub) Backlog(context.Context, string) (postgres.Backlog, error) { return s.b, s.err }

func readyBody(t *testing.T, srv *api.Server) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("readyz body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

func TestRetrievalProfileRefusesWritesThatNeverDrain(t *testing.T) {
	authn, err := auth.New([]config.Token{
		{Token: "agent-token", WorkspaceID: "ws", Role: auth.RoleAgent, ActorID: "ann"},
		{Token: "reviewer-token", WorkspaceID: "ws", Role: auth.RoleReviewer, ActorID: "rex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Ready:          readyFunc(func(context.Context) error { return nil }),
		Authn:          authn,
		BoundWorkspace: "ws",
		Profile:        "retrieval",
	})
	h := apicontract.Wrap(t, srv.Handler())
	call := func(method, path, token string) (int, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		h.ServeHTTP(rec, req)
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body["code"]
	}
	for _, c := range []struct{ method, path, token, code string }{
		{"POST", "/v1/gaps", "agent-token", api.ProfileDisabledCode},
		{"POST", "/v1/feedback", "agent-token", api.ProfileDisabledCode},
		{"POST", "/v1/experience/events", "agent-token", "experience_disabled"},
		{"POST", "/v1/gaps/g1/decision", "reviewer-token", api.ProfileDisabledCode},
		{"POST", "/v1/feedback/f1/classification", "reviewer-token", api.ProfileDisabledCode},
		{"POST", "/v1/feedback/f1/dismissal", "reviewer-token", api.ProfileDisabledCode},
		// Webhooks are refused before a signature or body is read.
		{"POST", "/v1/github/webhook", "", api.ProfileDisabledCode},
		{"POST", "/v1/sources/s1/events", "", api.ProfileDisabledCode},
	} {
		status, code := call(c.method, c.path, c.token)
		if status != http.StatusServiceUnavailable || code != c.code {
			t.Errorf("%s %s = %d %q, want 503 %q", c.method, c.path, status, code, c.code)
		}
	}
	// The role gate still answers first: a wrong role learns nothing about the profile.
	if status, code := call("POST", "/v1/gaps/g1/decision", "agent-token"); status != http.StatusForbidden || code != "forbidden" {
		t.Errorf("agent approval = %d %q", status, code)
	}
	// Reads are not refused by the profile (these answer 503 for the missing
	// store, with their own codes, not profile_disabled).
	for _, path := range []string{"/v1/search?q=x", "/v1/gaps", "/v1/workspace"} {
		if _, code := call("GET", path, "agent-token"); code == api.ProfileDisabledCode {
			t.Errorf("GET %s was refused by the profile", path)
		}
	}
}

func TestDefaultProfileKeepsWrites(t *testing.T) {
	authn, err := auth.New([]config.Token{{Token: "agent-token", WorkspaceID: "ws", Role: auth.RoleAgent, ActorID: "ann"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{Authn: authn, BoundWorkspace: "ws"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/gaps", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer agent-token")
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), api.ProfileDisabledCode) {
		t.Fatalf("default profile refused intake: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/github/webhook", strings.NewReader("{}")))
	if strings.Contains(rec.Body.String(), api.ProfileDisabledCode) {
		t.Fatalf("default profile refused the webhook: %s", rec.Body.String())
	}
}

func TestRetrievalReadinessNeedsAnActiveRelease(t *testing.T) {
	up := readyFunc(func(context.Context) error { return nil })
	for _, c := range []struct {
		name    string
		release api.ReleaseChecker
		status  int
	}{
		{"not wired", nil, http.StatusServiceUnavailable},
		{"no servable release", releaseStub{}, http.StatusServiceUnavailable},
		{"unreadable", releaseStub{err: errors.New("boom")}, http.StatusServiceUnavailable},
		{"servable", releaseStub{ok: true}, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := api.New(api.Deps{Ready: up, Release: c.release, BoundWorkspace: "ws", Profile: "retrieval"})
			status, body := readyBody(t, srv)
			if status != c.status {
				t.Fatalf("status = %d body = %v", status, body)
			}
			if status == http.StatusOK && (body["profile"] != "retrieval" || body["release"] != "active" || body["intake"] != "disabled") {
				t.Fatalf("body = %v", body)
			}
			if status != http.StatusOK && strings.Contains(body["message"].(string), "boom") {
				t.Fatalf("readiness leaked an internal error: %v", body)
			}
		})
	}
	// The database ping still comes first.
	srv := api.New(api.Deps{Ready: readyFunc(func(context.Context) error { return errors.New("down") }),
		Release: releaseStub{ok: true}, BoundWorkspace: "ws", Profile: "retrieval"})
	if status, _ := readyBody(t, srv); status != http.StatusServiceUnavailable {
		t.Fatalf("database down = %d", status)
	}
}

func TestFactoryReadinessReportsBacklogBesideReadiness(t *testing.T) {
	up := readyFunc(func(context.Context) error { return nil })
	srv := api.New(api.Deps{Ready: up, BoundWorkspace: "ws", Profile: "factory", Backlog: backlogStub{b: postgres.Backlog{
		QueuedInvestigations: 3, OldestInvestigation: 90 * time.Second, PendingPublications: 1, OldestPublication: 5 * time.Second, CountCap: 10000,
	}}})
	status, body := readyBody(t, srv)
	if status != http.StatusOK || body["profile"] != "factory" || body["intake"] != "enabled" || body["review"] != "disabled" {
		t.Fatalf("status = %d body = %v", status, body)
	}
	p, ok := body["processing"].(map[string]any)
	if !ok || p["state"] != "queued" || p["queued_investigations"] != float64(3) || p["oldest_investigation_seconds"] != float64(90) ||
		p["pending_publications"] != float64(1) || p["pending_source_syncs"] != float64(0) || p["count_cap"] != float64(10000) {
		t.Fatalf("processing = %v", body["processing"])
	}
	// An empty backlog is idle; an unreadable one is unknown and still ready.
	srv = api.New(api.Deps{Ready: up, BoundWorkspace: "ws", Profile: "factory", Backlog: backlogStub{}})
	if _, body := readyBody(t, srv); body["processing"].(map[string]any)["state"] != "idle" {
		t.Fatalf("idle = %v", body)
	}
	srv = api.New(api.Deps{Ready: up, BoundWorkspace: "ws", Profile: "factory", Backlog: backlogStub{err: errors.New("slow")}})
	if status, body := readyBody(t, srv); status != http.StatusOK || body["processing"] != "unknown" {
		t.Fatalf("unknown = %d %v", status, body)
	}
}

func TestDefaultReadinessIsUnchanged(t *testing.T) {
	srv := api.New(api.Deps{Ready: readyFunc(func(context.Context) error { return nil })})
	status, body := readyBody(t, srv)
	if status != http.StatusOK || len(body) != 1 || body["status"] != "ready" {
		t.Fatalf("status = %d body = %v", status, body)
	}
}
