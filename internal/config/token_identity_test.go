package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An unset token_env is recorded for factoryd's startup check, and an agent
// token without an actor is named at load time.
func TestUnsetTokenEnvAndActorlessAgentAreReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "workspace:\n  workspace_id: banking-demo\ntokens:\n" +
		"  - token_env: AKF_AGENT_TOKEN\n    workspace_id: banking-demo\n    role: agent\n" +
		"  - token_env: AKF_MISSING_TOKEN\n    workspace_id: banking-demo\n    role: curator\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, func(key string) string {
		if key == "AKF_AGENT_TOKEN" {
			return strings.Repeat("a", 40)
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.UnsetTokenEnvs, []string{"AKF_MISSING_TOKEN"}) {
		t.Fatalf("unset = %v", cfg.UnsetTokenEnvs)
	}
	found := false
	for _, w := range cfg.Warnings {
		found = found || (strings.Contains(w, "no actor_id") && strings.Contains(w, "actor_required"))
	}
	if !found {
		t.Fatalf("warnings %v", cfg.Warnings)
	}
}
