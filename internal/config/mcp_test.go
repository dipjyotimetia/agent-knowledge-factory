package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func loadYAML(t *testing.T, body string, env map[string]string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, func(k string) string { return env[k] })
}

const mcpBase = `
workspace:
  workspace_id: banking-demo
  display_name: Banking
  knowledge_repo: o/r
mcp:
  http:
    enabled: true
    public_url: https://akf.example.com
    tls:
      mode: proxy
      trusted_proxies: ["10.0.0.0/8", "192.168.1.5"]
    auth:
      mode: oauth
      issuer: https://login.example.com
      jwks_url: https://login.example.com/.well-known/jwks.json
      principals:
        - subject: agent-1
          workspace_id: banking-demo
          actor_id: agent-one
          role: agent
`

// 37-A: the remote endpoint is off unless the file enables it, and a file that
// does not mention it loads unchanged.
func Test37A_ConfigDefaultsDisabled(t *testing.T) {
	cfg, err := loadYAML(t, "workspace:\n  workspace_id: banking-demo\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCP.HTTP.Enabled {
		t.Fatal("remote MCP is on by default")
	}
	h := cfg.MCP.HTTP
	if h.MaxBytes() != 1<<20 || h.CallsPerMinute() != 300 || h.ConcurrentCalls() != 10 || h.Timeout() != 30*time.Second {
		t.Fatalf("defaults = %d %d %d %v", h.MaxBytes(), h.CallsPerMinute(), h.ConcurrentCalls(), h.Timeout())
	}
}

func Test37E_ValidProductionConfigLoads(t *testing.T) {
	cfg, err := loadYAML(t, mcpBase, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := cfg.MCP.HTTP
	if !h.Enabled || h.Resource() != "https://akf.example.com/mcp" || h.AudienceValue() != "https://akf.example.com/mcp" {
		t.Fatalf("resource/audience = %q %q", h.Resource(), h.AudienceValue())
	}
	if hosts := h.Hosts(); len(hosts) != 1 || hosts[0] != "akf.example.com" {
		t.Fatalf("hosts = %v", hosts)
	}
	if prefixes, err := h.TLS.TrustedProxyPrefixes(); err != nil || len(prefixes) != 2 || prefixes[1].Bits() != 32 {
		t.Fatalf("proxies = %v %v", prefixes, err)
	}
	if got := h.Auth.OAuthAlgorithms(); len(got) != 2 || got[0] != "RS256" {
		t.Fatalf("algorithms = %v", got)
	}
}

// 37-E: every unsafe or incomplete setting refuses to load with a message that
// names the setting.
func Test37E_UnsafeConfigRefused(t *testing.T) {
	cases := []struct {
		name, from, to, want string
		env                  map[string]string
	}{
		{"http public url", "https://akf.example.com", "http://akf.example.com", "public_url", nil},
		{"public url with path", "https://akf.example.com", "https://akf.example.com/x", "public_url", nil},
		{"no tls", "      mode: proxy\n      trusted_proxies: [\"10.0.0.0/8\", \"192.168.1.5\"]\n", "", "tls.mode", nil},
		{"proxy no peers", `trusted_proxies: ["10.0.0.0/8", "192.168.1.5"]`, `trusted_proxies: []`, "trusted_proxies", nil},
		{"proxy bad peer", `"192.168.1.5"`, `"not-an-ip"`, "trusted_proxies", nil},
		{"server tls no files", "mode: proxy", "mode: server", "cert_file", nil},
		{"unknown tls mode", "mode: proxy", "mode: none", "tls.mode", nil},
		{"no auth mode", "mode: oauth", "mode: none", "auth.mode", nil},
		{"static outside dev", "mode: oauth", "mode: static_bearer", "AKF_DEV", nil},
		{"http issuer", "issuer: https://login", "issuer: http://login", "issuer", nil},
		{"http jwks", "jwks_url: https://login", "jwks_url: http://login", "jwks_url", nil},
		{"hs256", "mode: oauth", "mode: oauth\n      algorithms: [HS256]", "algorithms", nil},
		{"none alg", "mode: oauth", "mode: oauth\n      algorithms: [none]", "algorithms", nil},
		{"bad skew", "mode: oauth", "mode: oauth\n      clock_skew: 1h", "clock_skew", nil},
		{"wildcard origin", "enabled: true", "enabled: true\n    allowed_origins: [\"*\"]", "allowed_origins", nil},
		{"wildcard subdomain", "enabled: true", "enabled: true\n    allowed_origins: [\"https://*.example.com\"]", "allowed_origins", nil},
		{"origin with path", "enabled: true", "enabled: true\n    allowed_origins: [\"https://a.example.com/app\"]", "allowed_origins", nil},
		{"origin trailing slash", "enabled: true", "enabled: true\n    allowed_origins: [\"https://a.example.com/\"]", "allowed_origins", nil},
		{"wildcard host", "enabled: true", "enabled: true\n    allowed_hosts: [\"*\"]", "allowed_hosts", nil},
		{"negative limit", "enabled: true", "enabled: true\n    tool_calls_per_minute: -1", "limits", nil},
		{"bad timeout", "enabled: true", "enabled: true\n    request_timeout: 1h", "request_timeout", nil},
		{"role curator", "role: agent", "role: curator", "role must be agent", nil},
		{"role reviewer", "role: agent", "role: reviewer", "role must be agent", nil},
		{"no actor", "actor_id: agent-one", "actor_id: \"\"", "actor_id", nil},
		{"detector actor", "actor_id: agent-one", "actor_id: detector", "actor_id", nil},
		{"wrong workspace", "workspace_id: banking-demo\n          actor", "workspace_id: other-ws\n          actor", "configured workspace", nil},
		{"no subject", "subject: agent-1", "subject: \"\"", "subject", nil},
		{"unknown scope", "role: agent", "role: agent\n          scopes: [admin]", "unknown scope", nil},
		{"operator is an mcp actor", "workspace:\n", "operator:\n  actor_id: agent-one\nworkspace:\n", "operator", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := strings.Replace(mcpBase, c.from, c.to, 1)
			if body == mcpBase {
				t.Fatalf("test edit did not apply: %q", c.from)
			}
			_, err := loadYAML(t, body, c.env)
			if err == nil {
				t.Fatal("unsafe configuration loaded")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not name %q", err, c.want)
			}
		})
	}
	// No principals at all.
	body := mcpBase[:strings.Index(mcpBase, "      principals:")]
	if _, err := loadYAML(t, body, nil); err == nil || !strings.Contains(err.Error(), "principals") {
		t.Fatalf("empty allowlist: %v", err)
	}
	// A disabled section is not validated: operators can stage configuration.
	if _, err := loadYAML(t, strings.Replace(strings.Replace(mcpBase, "enabled: true", "enabled: false", 1), "https://akf.example.com", "http://nonsense", 1), nil); err != nil {
		t.Fatalf("disabled section was validated: %v", err)
	}
}

// 37-E: static bearer is accepted only under AKF_DEV=1, plain http only for a
// loopback host, and loopback http only in dev.
func Test37E_DevModeIsExplicit(t *testing.T) {
	dev := `
workspace:
  workspace_id: banking-demo
mcp:
  http:
    enabled: true
    public_url: http://localhost:8080
    auth:
      mode: static_bearer
`
	if _, err := loadYAML(t, dev, nil); err == nil {
		t.Fatal("static bearer loaded outside dev")
	}
	cfg, err := loadYAML(t, dev, map[string]string{"AKF_DEV": "1"})
	if err != nil || cfg.MCP.HTTP.Auth.Mode != MCPAuthStaticToken {
		t.Fatalf("dev: %v", err)
	}
	remote := strings.Replace(dev, "localhost:8080", "akf.example.com", 1)
	if _, err := loadYAML(t, remote, map[string]string{"AKF_DEV": "1"}); err == nil {
		t.Fatal("plain http for a non-loopback host loaded in dev")
	}
	// Dev still needs a TLS declaration unless the public URL is loopback http.
	https := strings.Replace(dev, "http://localhost:8080", "https://akf.example.com", 1)
	if _, err := loadYAML(t, https, map[string]string{"AKF_DEV": "1"}); err == nil || !strings.Contains(err.Error(), "tls.mode") {
		t.Fatalf("https public url without tls mode: %v", err)
	}
}

// 37-E: limits can be lowered and never raised past their ceilings.
func Test37E_LimitsAreClamped(t *testing.T) {
	h := MCPHTTP{MaxRequestBytes: 1 << 30, ToolCallsPerMinute: 1 << 30, MaxConcurrentCalls: 1 << 30}
	if h.MaxBytes() != MCPMaxRequestBytes || h.CallsPerMinute() != MCPMaxToolCallsPerMin || h.ConcurrentCalls() != MCPMaxConcurrentCalls {
		t.Fatalf("ceilings not applied: %d %d %d", h.MaxBytes(), h.CallsPerMinute(), h.ConcurrentCalls())
	}
	h = MCPHTTP{MaxRequestBytes: 512, ToolCallsPerMinute: 5, MaxConcurrentCalls: 1, RequestTimeout: "2s"}
	if h.MaxBytes() != 512 || h.CallsPerMinute() != 5 || h.ConcurrentCalls() != 1 || h.Timeout() != 2*time.Second {
		t.Fatalf("lowering failed: %d %d %d %v", h.MaxBytes(), h.CallsPerMinute(), h.ConcurrentCalls(), h.Timeout())
	}
}

// group_agents admits agents by identity-provider group, so a new agent needs
// no allowlist entry and no restart. It is enough on its own, and it reserves
// the group actor prefix like identity.oidc.group_roles.
func TestMCPGroupAgents(t *testing.T) {
	body := strings.Replace(mcpBase, `      principals:
        - subject: agent-1
          workspace_id: banking-demo
          actor_id: agent-one
          role: agent
`, "      group_agents: [akf-agents]\n", 1)
	cfg, err := loadYAML(t, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if roles := cfg.MCP.HTTP.Auth.AgentRoleMap(); roles["akf-agents"] != "agent" || len(roles) != 1 {
		t.Fatalf("roles = %v", roles)
	}
	reserved := body + "stdio:\n  actor_id: oidc-bot\n"
	if _, err := loadYAML(t, reserved, nil); err == nil || !strings.Contains(err.Error(), "stdio.actor_id") {
		t.Fatalf("reserved actor prefix accepted: %v", err)
	}
	empty := strings.Replace(body, "      group_agents: [akf-agents]\n", "      group_agents: [\"\"]\n", 1)
	if _, err := loadYAML(t, empty, nil); err == nil {
		t.Fatal("an empty group was accepted")
	}
}
