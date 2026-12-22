package api_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
)

// signalRecorder is a ReviewSignaler that fails the way the Temporal-backed
// one does for an id it cannot resolve, and records that it was reached.
type signalRecorder struct{ calls int }

func (s *signalRecorder) Signal(context.Context, string, domain.ReviewSignal) error {
	s.calls++
	return context.DeadlineExceeded
}

// A malformed id on any {id} route names nothing: 404 (or 400 for a refused
// body), never a 5xx, and it reaches no downstream signal.
func TestMalformedIDOnEveryIDRouteIsNotAServerError(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "badid-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	az, err := auth.New([]config.Token{
		{Token: "agent", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"},
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator, ActorID: "operator"},
		{Token: "reviewer", WorkspaceID: ws, Role: auth.RoleReviewer, ActorID: "reviewer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	intake := gaps.NewService(app)
	signals := &signalRecorder{}
	srv := api.New(api.Deps{
		Logger:          slog.New(slog.DiscardHandler),
		Workspaces:      app,
		Authn:           az,
		GapIntake:       intake,
		Gaps:            intake,
		ReviewWorkspace: ws,
		Reviews:         signals,
		Feedback:        &feedback.Store{DB: app},
		Experience:      experience.NewService(app, config.Experience{Enabled: true}),
		Learning:        discovery.New(app, ws, config.Learning{DiscoveryEnabled: true}),
		Replay:          &replay.Store{DB: app, Workspace: ws},
	})
	handler := apicontract.Wrap(t, srv.Handler())

	bad := []string{"not-a-uuid", "00000000-0000-0000-0000-00000000000g", "'; DROP TABLE gaps; --", "%00", "é"}
	routes := []struct {
		method, path, token, body string
	}{
		{http.MethodGet, "/v1/gaps/%s", "curator", ""},
		{http.MethodPost, "/v1/gaps/%s/decision", "curator", `{"action":"merged"}`},
		{http.MethodPost, "/v1/gaps/%s/decision", "reviewer", `{"action":"reject","reason":"no"}`},
		{http.MethodGet, "/v1/evaluations/executions/%s", "curator", ""},
		{http.MethodGet, "/v1/experience/runs/%s", "agent", ""},
		{http.MethodGet, "/v1/experience/runs/%s", "curator", ""},
		{http.MethodGet, "/v1/feedback/%s", "agent", ""},
		{http.MethodGet, "/v1/feedback/%s", "reviewer", ""},
		{http.MethodPost, "/v1/feedback/%s/classification", "reviewer", `{"kind":"correction","scope":"task","reason_code":"wrong_key"}`},
		{http.MethodPost, "/v1/feedback/%s/dismissal", "reviewer", `{"reason_code":"noise"}`},
		{http.MethodGet, "/v1/learning-candidates/%s", "curator", ""},
	}
	for _, rt := range routes {
		for _, id := range bad {
			path := replaceID(rt.path, url.PathEscape(id))
			req := httptest.NewRequest(rt.method, path, bytes.NewBufferString(rt.body))
			req.Header.Set("Authorization", "Bearer "+rt.token)
			if rt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s as %s: %d %s", rt.method, path, rt.token, rec.Code, rec.Body)
			}
		}
	}
	if signals.calls != 0 {
		t.Fatalf("a malformed gap id reached the review signal %d times", signals.calls)
	}
}

func replaceID(pattern, id string) string {
	return string(bytes.Replace([]byte(pattern), []byte("%s"), []byte(id), 1))
}
