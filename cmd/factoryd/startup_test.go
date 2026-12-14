package main

import (
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// Outside AKF_DEV factoryd refuses to serve a degraded API.
func TestCheckProductionRefusesDegradedConfig(t *testing.T) {
	good := config.Config{DatabaseURL: "postgres://x", Workspace: config.Workspace{ID: "ws"}}
	if err := checkProduction(good); err != nil {
		t.Fatalf("good config: %v", err)
	}
	for name, mod := range map[string]func(*config.Config){
		"AKF_DATABASE_URL":  func(c *config.Config) { c.DatabaseURL = "" },
		"workspace_id":      func(c *config.Config) { c.Workspace.ID = "" },
		"AKF_CURATOR_TOKEN": func(c *config.Config) { c.UnsetTokenEnvs = []string{"AKF_CURATOR_TOKEN"} },
	} {
		c := good
		mod(&c)
		err := checkProduction(c)
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: %v", name, err)
		}
		c.Dev = true
		if err := checkProduction(c); err != nil {
			t.Fatalf("%s in dev: %v", name, err)
		}
	}
}

// The drain and write bounds cover the longest request a surface allows, so
// shutdown does not cut a request that is still within its timeout.
func TestTimeoutsCoverTheLongestRequest(t *testing.T) {
	cfg := config.Config{HTTP: config.HTTP{ReadTimeout: 30 * time.Second, RequestTimeout: 30 * time.Second}}
	got := timeoutsFor(cfg)
	if got.Read != 30*time.Second || got.Write != 40*time.Second || got.Drain != 35*time.Second {
		t.Fatalf("api only: %+v", got)
	}
	cfg.MCP.HTTP = config.MCPHTTP{Enabled: true, RequestTimeout: "60s"}
	if got := timeoutsFor(cfg); got.Write != 70*time.Second || got.Drain != 65*time.Second {
		t.Fatalf("with mcp: %+v", got)
	}
	cfg.HTTP.RequestTimeout = 0
	if got := timeoutsFor(cfg); got.Write != 0 {
		t.Fatalf("no request timeout keeps WriteTimeout off: %+v", got)
	}
}

func TestHostedShutdownBudgetIncludesRemoteMCPAndCleanup(t *testing.T) {
	cfg := config.Config{HTTP: config.HTTP{RequestTimeout: 5 * time.Second, ShutdownBudget: 8 * time.Second}}
	cfg.MCP.HTTP.Enabled = true // default MCP request timeout is 30 seconds
	got := timeoutsFor(cfg)
	join, flush := shutdownCleanup(cfg)
	if got.Drain != 6*time.Second || got.Drain+join+flush != 8*time.Second || got.Write != 40*time.Second {
		t.Fatalf("timeouts=%+v join=%v flush=%v", got, join, flush)
	}
}
