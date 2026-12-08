package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

func loadYAML(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Load(path, func(string) string { return "" })
}

const base = "workspace: {workspace_id: demo}\nsources:\n  - {id: contracts, provider: github, owner: a, repo: b, pin_sha: 0123456789012345678901234567890123456789}\n"

// 33-A: the lifecycle section is optional, validated and versioned. A
// workspace without it keeps the unconfigured policy.
func Test33AConfigLifecyclePolicy(t *testing.T) {
	cfg, err := loadYAML(t, base)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Lifecycle.Set() {
		t.Fatal("an absent section is configured")
	}
	pol, err := cfg.Lifecycle.Policy()
	if err != nil || pol.Configured || pol.Lead().Hours() != 336 {
		t.Fatalf("%+v %v", pol, err)
	}
	cfg, err = loadYAML(t, base+`lifecycle:
  default_owner: platform
  review_lead: 240h
  critical_types: [policy]
  critical_grace: 0s
  claim_patterns:
    - {id: dedupe, predicate: dedupe-key, pattern: "deduplicate by `+"`([A-Za-z]+)`"+`"}
  authority:
    - {id: r1, domain: banking, predicate: dedupe-key, sources: [contracts], precedence: 100}
  graph_stop_entities: [customer]
`)
	if err != nil {
		t.Fatal(err)
	}
	pol, err = cfg.Lifecycle.Policy()
	if err != nil || !pol.Configured || pol.Lead().Hours() != 240 || pol.Version() == "" || len(pol.Patterns) != 1 || pol.Patterns[0].Regexp() == nil ||
		len(pol.GraphStopEntities) != 1 {
		t.Fatalf("%+v %v", pol, err)
	}
}

func Test33AConfigLifecycleRejectsBadPolicy(t *testing.T) {
	for name, section := range map[string]string{
		"unknown source":  "lifecycle:\n  authority:\n    - {id: r, domain: d, predicate: p, sources: [nope], precedence: 1}\n",
		"no precedence":   "lifecycle:\n  authority:\n    - {id: r, domain: d, predicate: p, sources: [contracts]}\n",
		"no capture":      "lifecycle:\n  claim_patterns:\n    - {id: p, predicate: p, pattern: \"x\"}\n",
		"bad duration":    "lifecycle:\n  review_lead: soon\n",
		"too short lead":  "lifecycle:\n  review_lead: 1h\n",
		"bad owner":       "lifecycle:\n  default_owner: \"a b\"\n",
		"bad owner rule":  "lifecycle:\n  owners:\n    - {prefix: \"../x\", owner: o}\n",
		"negative grace":  "lifecycle:\n  critical_grace: -1h\n",
		"bad stop entity": "lifecycle:\n  graph_stop_entities: [\"a b\"]\n",
	} {
		if _, err := loadYAML(t, base+section); err == nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), "ghp_") {
			t.Errorf("error echoes content")
		}
	}
}
