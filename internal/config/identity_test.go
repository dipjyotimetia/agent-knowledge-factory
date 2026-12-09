package config

import (
	"strings"
	"testing"
	"time"
)

const identityBase = `
workspace:
  workspace_id: banking-demo
  knowledge_repo: o/r
identity:
  oidc:
    enabled: true
    issuer: https://login.example.com
    audience: https://akf.example.com/v1
    jwks_url: https://login.example.com/jwks.json
    group_claims: [groups, roles]
    principals:
      - subject: alice
        workspace_id: banking-demo
        actor_id: alice
        role: reviewer
    group_roles:
      - group: akf-agents
        role: agent
    group_tags:
      - group: finance
        tags: [group:finance]
`

func TestIdentityOIDCLoads(t *testing.T) {
	cfg, err := loadYAML(t, identityBase, nil)
	if err != nil {
		t.Fatal(err)
	}
	o := cfg.Identity.OIDC
	if !o.Enabled || o.RoleMap()["akf-agents"] != "agent" || TagMap(o.GroupTags)["finance"][0] != "group:finance" {
		t.Fatalf("oidc = %+v", o)
	}
	if got := o.AllowlistPrincipals(); len(got) != 1 || got[0].Role != "reviewer" {
		t.Fatalf("principals = %+v", got)
	}
	if !cfg.Identity.RateLimit.On() || cfg.Identity.RateLimit.PerMinute() != DefaultAPIRequestsPerMinute || cfg.Identity.RateLimit.Concurrent() != DefaultAPIConcurrentRequests {
		t.Fatalf("rate limit defaults = %+v", cfg.Identity.RateLimit)
	}
}

func TestIdentityOIDCRejects(t *testing.T) {
	cases := map[string][2]string{
		"no audience":         {"    audience: https://akf.example.com/v1\n", ""},
		"http issuer":         {"issuer: https://login.example.com", "issuer: http://login.example.com"},
		"hs256":               {"    group_claims:", "    algorithms: [HS256]\n    group_claims:"},
		"bad role":            {"        role: agent\n", "        role: admin\n"},
		"bad tag":             {"tags: [group:finance]", "tags: [acl:unknown]"},
		"bad claim name":      {"[groups, roles]", "[\"gr oups\"]"},
		"other workspace":     {"        workspace_id: banking-demo\n", "        workspace_id: other-demo\n"},
		"reserved actor":      {"        actor_id: alice\n", "        actor_id: oidc-alice\n"},
		"conflicting roles":   {"        role: agent\n", "        role: agent\n      - group: akf-agents\n        role: curator\n"},
		"nothing mapped":      {"    principals:\n      - subject: alice\n        workspace_id: banking-demo\n        actor_id: alice\n        role: reviewer\n    group_roles:\n      - group: akf-agents\n        role: agent\n", ""},
		"tags without values": {"        tags: [group:finance]\n", "        tags: []\n"},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(identityBase, edit[0], edit[1], 1)
			if body == identityBase {
				t.Fatal("edit did not apply")
			}
			if _, err := loadYAML(t, body, nil); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestIdentityRateLimitConfig(t *testing.T) {
	cfg, err := loadYAML(t, "identity:\n  rate_limit:\n    enabled: false\n    requests_per_minute: 10\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Identity.RateLimit.On() || cfg.Identity.RateLimit.PerMinute() != 10 {
		t.Fatalf("rate limit = %+v", cfg.Identity.RateLimit)
	}
	if _, err := loadYAML(t, "identity:\n  rate_limit:\n    requests_per_minute: -1\n", nil); err == nil {
		t.Fatal("negative quota accepted")
	}
}

func TestMCPGroupTagsValidated(t *testing.T) {
	ok := mcpBase + "      group_tags:\n        - group: finance\n          tags: [group:finance]\n"
	if _, err := loadYAML(t, ok, nil); err != nil {
		t.Fatal(err)
	}
	bad := mcpBase + "      group_tags:\n        - group: finance\n          tags: [\"Not A Tag!\"]\n"
	if _, err := loadYAML(t, bad, nil); err == nil {
		t.Fatal("invalid mcp group tag accepted")
	}
}

func TestStaticTokenExpiryConfig(t *testing.T) {
	env := map[string]string{"TOK": strings.Repeat("x", 40)}
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	base := "workspace:\n  workspace_id: banking-demo\ntokens:\n  - token_env: TOK\n    workspace_id: banking-demo\n    role: agent\n    actor_id: a1\n"

	cfg, err := loadYAML(t, base, env)
	if err != nil {
		t.Fatal(err)
	}
	if !hasWarning(cfg.Warnings, "no expires_at") {
		t.Fatalf("no warning for a token without expiry: %v", cfg.Warnings)
	}
	cfg, err = loadYAML(t, base+"    expires_at: "+future+"\n", env)
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(cfg.Warnings, "expires_at") {
		t.Fatalf("warning for a token with expiry: %v", cfg.Warnings)
	}
	cfg, err = loadYAML(t, base+"    expires_at: 2001-01-01T00:00:00Z\n", env)
	if err != nil || !hasWarning(cfg.Warnings, "expired") {
		t.Fatalf("expired token: err=%v warnings=%v", err, cfg.Warnings)
	}
	if _, err := loadYAML(t, base+"    expires_at: next week\n", env); err == nil {
		t.Fatal("bad expires_at accepted")
	}
	if _, err := loadYAML(t, base+"    expires_at: "+future+"\n    not_before: "+future+"\n", env); err == nil {
		t.Fatal("empty window accepted")
	}
	// Dev tokens do not warn.
	cfg, err = loadYAML(t, base, map[string]string{"TOK": "short", "AKF_DEV": "1"})
	if err != nil || hasWarning(cfg.Warnings, "expires_at") {
		t.Fatalf("dev: err=%v warnings=%v", err, cfg.Warnings)
	}
}

func hasWarning(ws []string, s string) bool {
	for _, w := range ws {
		if strings.Contains(w, s) {
			return true
		}
	}
	return false
}

// /v1 and remote MCP may not accept tokens of one issuer for one audience:
// /v1 ignores MCP scopes, so a scope-limited MCP token would carry full role
// rights there. A distinct /v1 audience loads.
func TestIdentityAndMCPAudiencesMustDiffer(t *testing.T) {
	mcp := mcpBase[strings.Index(mcpBase, "mcp:\n"):]
	shared := identityBase + strings.Replace(mcp, "      jwks_url:", "      audience: https://akf.example.com/v1\n      jwks_url:", 1)
	if _, err := loadYAML(t, shared, nil); err == nil || !strings.Contains(err.Error(), "share issuer and audience") {
		t.Fatalf("shared issuer and audience: %v", err)
	}
	// The MCP audience defaults to the resource (public_url + /mcp): sharing it
	// with /v1 is refused too, and a trailing slash on an issuer changes nothing.
	byDefault := strings.Replace(identityBase, "audience: https://akf.example.com/v1", "audience: https://akf.example.com/mcp", 1)
	byDefault = strings.Replace(byDefault, "issuer: https://login.example.com", "issuer: https://login.example.com/", 1) + mcp
	if _, err := loadYAML(t, byDefault, nil); err == nil {
		t.Fatal("/v1 accepted the default MCP audience of the same issuer")
	}
	if _, err := loadYAML(t, identityBase+mcp, nil); err != nil {
		t.Fatalf("distinct audiences: %v", err)
	}
	otherIssuer := strings.Replace(shared, "      issuer: https://login.example.com", "      issuer: https://other.example.com", 1)
	if _, err := loadYAML(t, otherIssuer, nil); err != nil {
		t.Fatalf("distinct issuers: %v", err)
	}
}

// While group_roles is set, no configured service actor may take the
// group-admitted namespace: not stdio, the trace operator or a remote MCP
// principal, as well as a static token.
func TestGroupActorNamespaceCoversServiceActors(t *testing.T) {
	for name, extra := range map[string]string{
		"stdio":          "stdio:\n  actor_id: oidc-bot\n",
		"trace operator": "traces:\n  operator_actor_id: OIDC-bot\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadYAML(t, identityBase+extra, nil); err == nil || !strings.Contains(err.Error(), "may not start with") {
				t.Fatalf("accepted: %v", err)
			}
			// Without group_roles the prefix is free.
			body := strings.Replace(identityBase, "    group_roles:\n      - group: akf-agents\n        role: agent\n", "", 1)
			if _, err := loadYAML(t, body+extra, nil); err != nil && strings.Contains(err.Error(), "may not start with") {
				t.Fatalf("refused without group_roles: %v", err)
			}
		})
	}
	cfg, err := loadYAML(t, identityBase, nil)
	if err != nil {
		t.Fatal(err)
	}
	mcp := []MCPPrincipal{{Subject: "svc", WorkspaceID: "banking-demo", ActorID: "oidc-svc", Role: "agent"}}
	if err := cfg.Identity.checkGroupActorNamespace(nil, mcp, "", ""); err == nil {
		t.Fatal("an mcp principal in the group namespace was accepted")
	}
	mcp[0].ActorID = "svc"
	if err := cfg.Identity.checkGroupActorNamespace(nil, mcp, "bot", "op"); err != nil {
		t.Fatal(err)
	}
}
