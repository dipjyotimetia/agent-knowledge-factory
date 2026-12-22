package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
)

type readyFunc func(context.Context) error

func (f readyFunc) Ping(ctx context.Context) error { return f(ctx) }

type spaceFunc func(context.Context, string) (postgres.Workspace, error)

func (f spaceFunc) GetWorkspace(ctx context.Context, id string) (postgres.Workspace, error) {
	return f(ctx, id)
}

func TestHealthAndWorkspaceScope(t *testing.T) {
	authn, err := auth.New([]config.Token{
		{Token: "agent-secret", WorkspaceID: "banking-demo", Role: auth.RoleAgent},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Ready: readyFunc(func(context.Context) error { return nil }),
		Workspaces: spaceFunc(func(_ context.Context, id string) (postgres.Workspace, error) {
			if id != "banking-demo" {
				t.Fatalf("store was queried for %s", id)
			}
			return postgres.Workspace{ID: id, DisplayName: "Banking", KnowledgeRepo: "knowledge-factory-demo-knowledge", RetentionDays: 30}, nil
		}),
		Authn: authn,
	})
	handler := apicontract.Wrap(t, srv.Handler())

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health = %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/workspace?workspace_id=other-demo", nil)
	req.Header.Set("Authorization", "Bearer agent-secret")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-workspace status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	req.Header.Set("Authorization", "Bearer agent-secret")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("workspace status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["workspace_id"] != "banking-demo" {
		t.Fatalf("body = %v", body)
	}
}

func TestAgentCannotListProposals(t *testing.T) {
	authn, err := auth.New([]config.Token{{Token: "agent-secret", WorkspaceID: "banking-demo", Role: "agent", ActorID: "alice"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Authn: authn,
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/proposals", nil)
	req.Header.Set("Authorization", "Bearer agent-secret")
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}

type gapFunc func(context.Context, string, string) (domain.Gap, error)

func (f gapFunc) ListPage(context.Context, string, experience.Cursor, int) ([]domain.Gap, error) {
	return nil, nil
}
func (f gapFunc) ListForAgent(context.Context, string, string, experience.Cursor, int) ([]domain.Gap, error) {
	return nil, nil
}
func (f gapFunc) Status(ctx context.Context, workspaceID, id string) (domain.Gap, error) {
	return f(ctx, workspaceID, id)
}
func (f gapFunc) StatusForAgent(ctx context.Context, workspaceID, id, _ string) (domain.Gap, error) {
	return f(ctx, workspaceID, id)
}

type signalFunc func(context.Context, string, domain.ReviewSignal) error

func (f signalFunc) Signal(ctx context.Context, id string, signal domain.ReviewSignal) error {
	return f(ctx, id, signal)
}

func TestShowGapAndApprovalErrors(t *testing.T) {
	authn, err := auth.New([]config.Token{
		{Token: "review-secret", WorkspaceID: "banking-demo", Role: "reviewer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := api.Deps{
		Authn: authn,
		Gaps: gapFunc(func(context.Context, string, string) (domain.Gap, error) {
			return domain.Gap{}, errors.New("database unavailable")
		}),
	}
	srv := api.New(deps)
	req := httptest.NewRequest(http.MethodGet, "/v1/gaps/"+uuid.NewString(), nil)
	req.Header.Set("Authorization", "Bearer review-secret")
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("store error status %d", rec.Code)
	}
	deps.Gaps = gapFunc(func(context.Context, string, string) (domain.Gap, error) {
		return domain.Gap{}, gaps.ErrNotFound
	})
	srv = api.New(deps)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/gaps/gap-1", nil)
	req.Header.Set("Authorization", "Bearer review-secret")
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing gap status %d", rec.Code)
	}
	deps.Reviews = signalFunc(func(context.Context, string, domain.ReviewSignal) error {
		return publication.ErrUnmapped
	})
	srv = api.New(deps)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/gaps/0b0c6e0e-9a8f-4f43-9d1e-0d6c1b2a3c4d/decision", strings.NewReader(`{"action":"reject"}`))
	req.Header.Set("Authorization", "Bearer review-secret")
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "unmapped_pull_request") {
		t.Fatalf("unmapped status %d body %s", rec.Code, rec.Body)
	}
	deps.Reviews = signalFunc(func(context.Context, string, domain.ReviewSignal) error {
		return publication.ErrIdentity
	})
	srv = api.New(deps)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/gaps/0b0c6e0e-9a8f-4f43-9d1e-0d6c1b2a3c4d/decision", strings.NewReader(`{"action":"reject"}`))
	req.Header.Set("Authorization", "Bearer review-secret")
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("identity status %d body %s", rec.Code, rec.Body)
	}
}

func TestReadyzFailure(t *testing.T) {
	srv := api.New(api.Deps{
		Ready: readyFunc(func(context.Context) error { return errors.New("down") }),
	})
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
}
