package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/jackc/pgx/v5"
)

func TestReviewAndEvaluationsRefuseAgents(t *testing.T) {
	authn, err := auth.New([]config.Token{
		{Token: "agent-token-0123456789abcdefghij", WorkspaceID: "ws", Role: auth.RoleAgent, ActorID: "agent-a"},
		{Token: "curator-token-0123456789abcdefgh", WorkspaceID: "ws", Role: auth.RoleCurator, ActorID: "curator"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Authn: authn,
	})
	for _, path := range []string{"/v1/review", "/v1/evaluations"} {
		for token, want := range map[string]int{
			"agent-token-0123456789abcdefghij": http.StatusForbidden,
			"curator-token-0123456789abcdefgh": http.StatusServiceUnavailable, // allowed, then no database
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
			if rec.Code != want {
				t.Errorf("%s with %s: status %d, want %d", path, strings.SplitN(token, "-", 2)[0], rec.Code, want)
			}
		}
	}
}

// panicDB fails the test run if the handler reaches the database.
type panicDB struct{}

func (panicDB) WithWorkspace(context.Context, string, func(context.Context, pgx.Tx) error) error {
	panic("database reached before the workspace binding was checked")
}

func TestSourceWebhookRefusesAnotherWorkspaceBeforeTheDatabase(t *testing.T) {
	srv := api.New(api.Deps{
		BoundWorkspace: "home-ws",
		// A nil-pointer DB would panic if the handler reached it.
		SourceEvents: &sources.WebhookIngest{DB: panicDB{}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/sources/src1/events", strings.NewReader(`{}`))
	req.Header.Set("X-AKF-Workspace", "other-ws")
	req.Header.Set("X-AKF-Timestamp", "1")
	req.Header.Set("X-AKF-Signature-256", "sha256=00")
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}
