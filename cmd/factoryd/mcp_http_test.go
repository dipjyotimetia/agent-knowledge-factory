package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
)

type nopReader struct{}

func (nopReader) SearchRevision(context.Context, string, string, string, int, string) ([]index.Hit, error) {
	return nil, nil
}
func (nopReader) Get(context.Context, string, string, string) (index.Item, error) {
	return index.Item{}, index.ErrNotFound
}

type nopRetrieval struct{}

func (nopRetrieval) Search(context.Context, string, retrieval.SearchRequest) (retrieval.SearchResponse, error) {
	return retrieval.SearchResponse{}, nil
}
func (nopRetrieval) Context(context.Context, string, retrieval.ContextRequest) (retrieval.ContextBundle, error) {
	return retrieval.ContextBundle{}, nil
}

func inputs() remoteInputs {
	return remoteInputs{Reader: nopReader{}, Retrieval: nopRetrieval{}, Gaps: gaps.NewMemory()}
}

func prodConfig(iss *fakeissuer.Issuer) config.Config {
	return config.Config{
		Workspace: config.Workspace{ID: "ws-a"},
		MCP: config.MCP{HTTP: config.MCPHTTP{
			Enabled: true, PublicURL: "https://akf.test",
			TLS: config.MCPTLS{Mode: config.MCPTLSProxy, TrustedProxies: []string{"127.0.0.1"}},
			Auth: config.MCPAuth{Mode: config.MCPAuthOAuth, Issuer: "https://issuer.test", JWKSURL: "https://issuer.test/jwks",
				Principals: []config.MCPPrincipal{{Subject: "agent-a", WorkspaceID: "ws-a", ActorID: "actor-a", Role: "agent"}}},
		}},
	}
}

// 37-A: remote MCP is absent unless enabled. A nil endpoint mounts nothing and
// reports itself disabled, and the control API is exactly as it was.
func Test37A_DisabledByDefaultMountsNothing(t *testing.T) {
	var none *remoteMCP
	if none.Status() != "disabled" {
		t.Fatalf("status = %q", none.Status())
	}
	api := api.New(api.Deps{}).Handler()
	h := none.Mount(api)
	for _, path := range []string{"/mcp", "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}")))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d while disabled", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
}

// 37-E: missing authentication, TLS or origin configuration, or a missing
// store, stops startup with an explicit error. No partial endpoint is returned.
func Test37E_UnsafeConfigurationFailsStartup(t *testing.T) {
	iss := fakeissuer.New(t)
	log := slog.New(slog.DiscardHandler)
	cases := map[string]func(*config.Config, *remoteInputs){
		"no auth mode":          func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Mode = "" },
		"no tls":                func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.TLS = config.MCPTLS{} },
		"proxy without peers":   func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.TLS.TrustedProxies = nil },
		"server tls no key":     func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.TLS = config.MCPTLS{Mode: "server", CertFile: "c"} },
		"static outside dev":    func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Mode = config.MCPAuthStaticToken },
		"http public url":       func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.PublicURL = "http://akf.test" },
		"http issuer":           func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Issuer = "http://issuer.test" },
		"http jwks":             func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.JWKSURL = "http://issuer.test/jwks" },
		"no principals":         func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Principals = nil },
		"wildcard origin":       func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.AllowedOrigins = []string{"*"} },
		"principal wrong ws":    func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Principals[0].WorkspaceID = "ws-other" },
		"curator principal":     func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Principals[0].Role = "curator" },
		"no actor":              func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Principals[0].ActorID = "" },
		"unknown scope":         func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Principals[0].Scopes = []string{"admin"} },
		"hs256":                 func(c *config.Config, _ *remoteInputs) { c.MCP.HTTP.Auth.Algorithms = []string{"HS256"} },
		"no workspace":          func(c *config.Config, _ *remoteInputs) { c.Workspace.ID = "" },
		"no database":           func(_ *config.Config, in *remoteInputs) { in.Reader = nil },
		"no gap store":          func(_ *config.Config, in *remoteInputs) { in.Gaps = nil },
		"static without tokens": nil, // handled below
	}
	for name, mod := range cases {
		if mod == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			cfg, in := prodConfig(iss), inputs()
			mod(&cfg, &in)
			m, err := buildRemoteMCP(context.Background(), log, cfg, in)
			if err == nil || m != nil {
				t.Fatalf("started with unsafe configuration: %v", err)
			}
		})
	}
	// Static bearer is allowed only in dev, and needs tokens.
	cfg, in := prodConfig(iss), inputs()
	cfg.Dev = true
	cfg.MCP.HTTP.Auth.Mode = config.MCPAuthStaticToken
	if m, err := buildRemoteMCP(context.Background(), log, cfg, in); err == nil || m != nil {
		t.Fatalf("static_bearer without tokens started: %v", err)
	}
	in.Authn, _ = auth.New([]config.Token{{Token: "dev", WorkspaceID: "ws-a", Role: "agent", ActorID: "dev-actor"}})
	if m, err := buildRemoteMCP(context.Background(), log, cfg, in); err != nil || m == nil {
		t.Fatalf("static_bearer in dev: %v", err)
	}
	// A valid production configuration starts.
	good := prodConfig(iss)
	good.Dev = true // the fake issuer's key set is served over loopback http
	good.MCP.HTTP.Auth.Issuer, good.MCP.HTTP.Auth.JWKSURL = iss.Name, iss.JWKSURL()
	if m, err := buildRemoteMCP(context.Background(), log, good, inputs()); err != nil || m == nil {
		t.Fatalf("valid configuration: %v", err)
	}
}

// 37-A/37-E: mounted, the endpoint sits beside the control API. /mcp demands a
// token, the metadata is public, the API and health routes are unchanged, and
// readiness shows the endpoint state.
func Test37A_MountedBesideControlAPI(t *testing.T) {
	iss := fakeissuer.New(t)
	cfg := prodConfig(iss)
	cfg.Dev = true
	cfg.MCP.HTTP.Auth.Issuer, cfg.MCP.HTTP.Auth.JWKSURL, cfg.MCP.HTTP.Auth.Audience = iss.Name, iss.JWKSURL(), iss.Audience
	m, err := buildRemoteMCP(context.Background(), slog.New(slog.DiscardHandler), cfg, inputs())
	if err != nil {
		t.Fatal(err)
	}
	apiServer := api.New(api.Deps{
		Ready:     readyOK{},
		Authn:     mustAuthn(t),
		MCPStatus: m.Status,
	})
	srv := httptest.NewServer(m.Mount(apiServer.Handler()))
	t.Cleanup(srv.Close)

	do := func(method, path, token, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Host = "akf.test"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
	if code, _ := do(http.MethodPost, "/mcp", "", initBody); code != 401 {
		t.Fatalf("unauthenticated /mcp = %d", code)
	}
	if code, body := do(http.MethodPost, "/mcp", iss.Token("agent-a", config.ScopeKnowledgeRead), initBody); code != 200 || !strings.Contains(body, "2025-11-25") {
		t.Fatalf("authenticated initialize = %d %s", code, body)
	}
	if code, body := do(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "", ""); code != 200 || !strings.Contains(body, `"resource":"https://akf.test/mcp"`) {
		t.Fatalf("metadata = %d %s", code, body)
	}
	if code, _ := do(http.MethodGet, "/v1/workspace", iss.Token("agent-a", config.ScopeKnowledgeRead), ""); code != 401 {
		t.Fatalf("an OAuth token was accepted by the control API: %d", code)
	}
	if code, _ := do(http.MethodGet, "/healthz", "", ""); code != 200 {
		t.Fatalf("healthz = %d", code)
	}
	code, body := do(http.MethodGet, "/readyz", "", "")
	var ready map[string]string
	if err := json.Unmarshal([]byte(body), &ready); err != nil || code != 200 || ready["mcp"] != "enabled" {
		t.Fatalf("readyz = %d %s", code, body)
	}
	if strings.Contains(body, iss.Name) || strings.Contains(body, "jwks") {
		t.Fatal("readyz leaks issuer detail")
	}
}

type readyOK struct{}

func (readyOK) Ping(context.Context) error { return nil }

func mustAuthn(t *testing.T) *auth.Authenticator {
	t.Helper()
	a, err := auth.New([]config.Token{{Token: "api-token", WorkspaceID: "ws-a", Role: "agent", ActorID: "api-actor"}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}
