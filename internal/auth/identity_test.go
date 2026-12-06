package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
)

func groupVerifier(t *testing.T, iss *fakeissuer.Issuer) *auth.OAuthVerifier {
	return verifier(t, iss, func(c *auth.OAuthConfig) {
		c.Principals = []config.MCPPrincipal{{Subject: "listed", WorkspaceID: "ws-a", ActorID: "listed-actor", Role: "curator", AuthzTags: []string{"team:base"}}}
		c.GroupClaims = []string{"groups", "roles"}
		c.GroupRoles = map[string]string{"akf-reviewers": "reviewer", "akf-agents": "agent", "akf-curators": "curator"}
		c.GroupTags = map[string][]string{"finance": {"group:finance"}, "akf-reviewers": {"group:review"}}
		c.GroupWorkspace = "ws-a"
	})
}

func signed(iss *fakeissuer.Issuer, sub string, extra map[string]any) string {
	c := iss.Claims(sub, config.ScopeKnowledgeRead)
	for k, v := range extra {
		c[k] = v
	}
	return iss.Sign("k1", c)
}

func TestOIDCGroupMapping(t *testing.T) {
	iss := fakeissuer.New(t)
	v := groupVerifier(t, iss)
	ctx := context.Background()

	// A listed subject keeps its configured role; mapped groups add tags,
	// unknown groups add nothing.
	got, err := v.VerifyBearer(ctx, signed(iss, "listed", map[string]any{"groups": []any{"finance", "unknown", "akf-agents"}}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Principal.Role != "curator" || got.Principal.ActorID != "listed-actor" {
		t.Fatalf("principal = %+v", got.Principal)
	}
	if !slices.Equal(got.Principal.AuthzTags, []string{"group:finance", "team:base"}) {
		t.Fatalf("tags = %v", got.Principal.AuthzTags)
	}

	// An unlisted subject is admitted only through a group role, bound to the
	// configured workspace and a derived actor.
	got, err = v.VerifyBearer(ctx, signed(iss, "user-42", map[string]any{"roles": "akf-reviewers"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Principal.Role != "reviewer" || got.Principal.WorkspaceID != "ws-a" || got.Principal.ActorID != "oidc-user-42" {
		t.Fatalf("group principal = %+v", got.Principal)
	}
	if !slices.Equal(got.Principal.AuthzTags, []string{"group:review"}) {
		t.Fatalf("group tags = %v", got.Principal.AuthzTags)
	}

	// A subject that is not a valid actor id gets a stable hashed actor.
	a, err := v.VerifyBearer(ctx, signed(iss, "auth0|abc def", map[string]any{"groups": []any{"akf-agents"}}))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := v.VerifyBearer(ctx, signed(iss, "auth0|abc def", map[string]any{"groups": []any{"akf-agents"}}))
	if !strings.HasPrefix(a.Principal.ActorID, "oidc-") || a.Principal.ActorID != b.Principal.ActorID || strings.Contains(a.Principal.ActorID, "|") {
		t.Fatalf("hashed actor = %q / %q", a.Principal.ActorID, b.Principal.ActorID)
	}

	rejects := []struct {
		name, token, reason string
	}{
		{"unknown groups only", signed(iss, "user-1", map[string]any{"groups": []any{"finance", "admins"}}), "unmapped"},
		{"no groups", signed(iss, "user-1", nil), "unmapped"},
		{"two roles", signed(iss, "user-1", map[string]any{"groups": []any{"akf-agents", "akf-reviewers"}}), "ambiguous_group_role"},
		{"claim not configured", signed(iss, "user-1", map[string]any{"teams": []any{"akf-agents"}}), "unmapped"},
		{"non-string group", signed(iss, "user-1", map[string]any{"groups": []any{map[string]any{"x": "akf-agents"}, 7}}), "unmapped"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.VerifyBearer(ctx, tc.token)
			if !errors.Is(err, auth.ErrInvalidToken) || auth.Reason(err) != tc.reason {
				t.Fatalf("err = %v, want %s", err, tc.reason)
			}
		})
	}
}

// A raw claim value is never a tag: an MCP principal without group_tags keeps
// exactly its configured tags whatever the token's groups say.
func TestOIDCGroupClaimsNeverBecomeTags(t *testing.T) {
	iss := fakeissuer.New(t)
	v := verifier(t, iss, func(c *auth.OAuthConfig) { c.GroupClaims = []string{"groups"} })
	got, err := v.VerifyBearer(context.Background(), signed(iss, "agent-a", map[string]any{"groups": []any{"group:finance", "acl:unknown"}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Principal.AuthzTags) != 0 {
		t.Fatalf("raw groups became tags: %v", got.Principal.AuthzTags)
	}
}

func TestOIDCVerifierNeedsAllowlistOrGroupRoles(t *testing.T) {
	iss := fakeissuer.New(t)
	_, err := auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: iss.Name, Audience: iss.Audience, JWKSURL: iss.JWKSURL(), AllowInsecureHTTP: true,
		GroupRoles: map[string]string{"g": "agent"}})
	if err == nil {
		t.Fatal("group roles without a workspace accepted")
	}
}

func TestRequestAuthenticatorStaticThenOIDC(t *testing.T) {
	iss := fakeissuer.New(t)
	v := groupVerifier(t, iss)
	static, err := auth.New([]config.Token{{Token: "static-token", WorkspaceID: "ws-a", Role: "agent", ActorID: "static-actor"}})
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	h := auth.RequestAuthenticator{Static: static, Bearer: v, OnReject: func(r string) { reasons = append(reasons, r) }}.Middleware(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, _ := auth.FromContext(r.Context())
			_, _ = w.Write([]byte(p.Role + "/" + p.ActorID))
		}))
	call := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("static-token"); rec.Code != 200 || rec.Body.String() != "agent/static-actor" {
		t.Fatalf("static = %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(signed(iss, "user-9", map[string]any{"groups": []any{"akf-curators"}})); rec.Code != 200 || rec.Body.String() != "curator/oidc-user-9" {
		t.Fatalf("oidc = %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(signed(iss, "user-9", map[string]any{"groups": []any{"nobody"}})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unmapped oidc = %d", rec.Code)
	}
	if rec := call("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong = %d", rec.Code)
	}
	if !slices.Contains(reasons, "unmapped") {
		t.Fatalf("reasons = %v", reasons)
	}
}

func TestStaticTokenWindow(t *testing.T) {
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	authn, err := auth.New([]config.Token{
		{Token: "expired", WorkspaceID: "ws-a", Role: "agent", ExpiresAt: past},
		{Token: "live", WorkspaceID: "ws-a", Role: "agent", ExpiresAt: future},
		{Token: "early", WorkspaceID: "ws-a", Role: "agent", NotBefore: future},
		{Token: "forever", WorkspaceID: "ws-a", Role: "agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for token, want := range map[string]bool{"expired": false, "live": true, "early": false, "forever": true} {
		if _, ok := authn.Authenticate(token); ok != want {
			t.Fatalf("%s accepted = %v, want %v", token, ok, want)
		}
	}
	if _, err := auth.New([]config.Token{{Token: "x", WorkspaceID: "ws-a", Role: "agent", ExpiresAt: "tomorrow"}}); err == nil {
		t.Fatal("bad expires_at accepted")
	}
}
