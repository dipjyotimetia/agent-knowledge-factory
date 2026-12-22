package api_test

import (
	"context"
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
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
)

// /v1 behind an OIDC verifier (Deps.Bearer): a verified token is held to
// the same role gate, process workspace binding and per-actor limit as a
// static token, and a token minted for another audience (the MCP resource) is
// refused.
func TestOIDCBearerOnTheControlAPI(t *testing.T) {
	iss := fakeissuer.New(t)
	iss.Audience = "https://akf.test/v1"
	verifier, err := auth.NewOAuthVerifier(auth.OAuthConfig{
		Issuer: iss.Name, Audience: iss.Audience, JWKSURL: iss.JWKSURL(), ClockSkew: 5 * time.Second,
		AllowInsecureHTTP: true, HTTPClient: iss.Client(),
		Principals: []config.MCPPrincipal{
			{Subject: "agent-sub", WorkspaceID: "banking-demo", ActorID: "agent-one", Role: auth.RoleAgent},
			{Subject: "reviewer-sub", WorkspaceID: "banking-demo", ActorID: "rev-one", Role: auth.RoleReviewer},
			{Subject: "elsewhere-sub", WorkspaceID: "other-demo", ActorID: "far-one", Role: auth.RoleReviewer},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Workspaces: spaceFunc(func(_ context.Context, id string) (postgres.Workspace, error) {
			return postgres.Workspace{ID: id, DisplayName: id}, nil
		}),
		Bearer:         verifier,
		BoundWorkspace: "banking-demo",
		ActorLimits:    api.NewActorLimits(3, 0),
	})
	handler := apicontract.Wrap(t, srv.Handler())
	call := func(token, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	agent := iss.Token("agent-sub", auth.ScopeKnowledgeRead)
	if rec := call(agent, "/v1/workspace"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"banking-demo"`) {
		t.Fatalf("agent workspace read: %d %s", rec.Code, rec.Body)
	}
	// The role gate applies: an agent may not read proposals.
	if rec := call(agent, "/v1/proposals"); rec.Code != http.StatusForbidden {
		t.Fatalf("agent proposals: %d %s", rec.Code, rec.Body)
	}
	// A reviewer passes the gate (no database here, so 503 after it).
	reviewer := iss.Token("reviewer-sub")
	if rec := call(reviewer, "/v1/proposals"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("reviewer proposals: %d %s", rec.Code, rec.Body)
	}
	// A principal of another workspace is refused by the process binding.
	if rec := call(iss.Token("elsewhere-sub"), "/v1/workspace"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "workspace_refused") {
		t.Fatalf("other workspace: %d %s", rec.Code, rec.Body)
	}
	// A token for another audience, such as the MCP resource, is not a /v1 token.
	mcpClaims := iss.Claims("agent-sub", auth.ScopeKnowledgeRead)
	mcpClaims["aud"] = "https://akf.test/mcp"
	if rec := call(iss.Sign("k1", mcpClaims), "/v1/workspace"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("mcp-audience token on /v1: %d %s", rec.Code, rec.Body)
	}
	// An unmapped subject is refused however valid its signature.
	if rec := call(iss.Token("stranger"), "/v1/workspace"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unmapped subject: %d %s", rec.Code, rec.Body)
	}
	// The per-actor quota counts OIDC callers by actor: the agent has spent 2
	// of 3, so its third call passes and its fourth is limited, while the
	// reviewer keeps its own budget.
	if rec := call(agent, "/v1/workspace"); rec.Code != http.StatusOK {
		t.Fatalf("third agent call: %d", rec.Code)
	}
	if rec := call(agent, "/v1/workspace"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("fourth agent call: %d %s", rec.Code, rec.Body)
	}
	if rec := call(reviewer, "/v1/workspace"); rec.Code != http.StatusOK {
		t.Fatalf("reviewer after agent quota: %d %s", rec.Code, rec.Body)
	}
}
