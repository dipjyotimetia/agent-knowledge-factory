package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
)

// 30-F: the candidate routes show a procedure candidate with its steps, support
// and counterexamples to curators and reviewers only, never to an agent, and
// another workspace's caller gets the same answer as for a missing object.
func Test30FProcedureCandidatesAreReadOnlyToCuratorsAndWorkspaceScoped(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "procapi-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	az, err := auth.New([]config.Token{
		{Token: "alice", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"},
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator, ActorID: "curator"},
		{Token: "other", WorkspaceID: "other-workspace", Role: auth.RoleCurator, ActorID: "curator2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Learning{DiscoveryEnabled: true, ProcedureMiningEnabled: true,
		ProcedureTools: []config.ProcedureTool{{Name: "run_tests", Purpose: "run-suite"}, {Name: "check_output", Purpose: "check"}}}
	exp := experience.NewService(app, config.Experience{Enabled: true, RateEventsPerMinute: 100000})
	exp.Clock = func() time.Time { return learningtest.Base.Add(6 * time.Hour) }
	svc := discovery.New(app, ws, cfg)
	svc.Clock = func() time.Time { return learningtest.Base.Add(7 * time.Hour) }
	procedure.Enable(svc, cfg)
	for i, id := range []string{"a", "b", "c"} {
		run := learningtest.Run{ID: id, Actor: "qe-" + id, Task: "suite-check", OffsetMinutes: 10 * (i + 1), Outcome: "success", Check: "success",
			Steps: []learningtest.Step{{Tool: "run_tests"}, {Tool: "check_output"}}}
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes("")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := exp.IngestNative(context.Background(), auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: run.Actor}, raw); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Logger:     slog.New(slog.NewTextHandler(&strings.Builder{}, nil)),
		Workspaces: app,
		Authn:      az,
		Learning:   svc,
	})
	get := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
		return rec
	}
	list := get("/v1/learning-candidates?kind=procedure-opportunity", "curator")
	var page struct {
		Candidates []struct {
			ID, Status string
		} `json:"candidates"`
	}
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &page) != nil || len(page.Candidates) != 1 || page.Candidates[0].Status != "eligible" {
		t.Fatalf("list = %d %s", list.Code, list.Body)
	}
	id := page.Candidates[0].ID
	show := get("/v1/learning-candidates/"+id, "curator")
	var detail struct {
		Extension struct {
			Steps []struct{ Tool string } `json:"steps"`
			Runs  int                     `json:"distinct_success_runs"`
			Note  string                  `json:"note"`
		} `json:"extension"`
	}
	if show.Code != http.StatusOK || json.Unmarshal(show.Body.Bytes(), &detail) != nil || len(detail.Extension.Steps) != 2 || detail.Extension.Runs != 3 ||
		!strings.Contains(detail.Extension.Note, "does not show") {
		t.Fatalf("show = %d %s", show.Code, show.Body)
	}
	for _, leak := range []string{"qe-a", "check-a", "suite-check-run"} {
		if strings.Contains(show.Body.String(), leak) {
			t.Fatalf("the detail leaks %q", leak)
		}
	}
	if rec := get("/v1/learning-candidates/"+id, "alice"); rec.Code != http.StatusForbidden {
		t.Fatalf("agent = %d", rec.Code)
	}
	if rec := get("/v1/learning-candidates/"+id, "other"); rec.Code != http.StatusNotFound {
		t.Fatalf("other workspace = %d", rec.Code)
	}
}
