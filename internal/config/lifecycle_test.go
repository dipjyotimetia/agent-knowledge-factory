package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// 33-A: the lifecycle section is optional and parsed strictly. config owns the
// durations and the authority rules' source references; the patterns, rules
// and owners are validated by runtime.LifecyclePolicy (see
// internal/runtime/policy_test.go).
func Test33AConfigLifecycleSection(t *testing.T) {
	cfg, err := loadYAML(t, base)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Lifecycle.Set() {
		t.Fatal("an absent section is configured")
	}
	if w, err := cfg.Lifecycle.Windows(); err != nil || w != (config.LifecycleWindows{}) {
		t.Fatalf("%+v %v", w, err)
	}
	cfg, err = loadYAML(t, base+`lifecycle:
  default_owner: platform
  review_lead: 240h
  critical_types: [policy]
  critical_grace: 0s
  ordinary_max_overdue: 720h
  claim_patterns:
    - {id: dedupe, predicate: dedupe-key, pattern: "deduplicate by `+"`([A-Za-z]+)`"+`", domain: banking, subject: payments, normalize: lower}
  authority:
    - {id: r1, domain: banking, predicate: dedupe-key, sources: [contracts], precedence: 100}
  graph_stop_entities: [customer]
`)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Lifecycle
	if !l.Set() || len(l.ClaimPatterns) != 1 || len(l.Authority) != 1 || len(l.GraphStopEntities) != 1 {
		t.Fatalf("%+v", l)
	}
	if p := l.ClaimPatterns[0]; p.ID != "dedupe" || p.Domain != "banking" || p.Subject != "payments" || p.Normalize != "lower" {
		t.Fatalf("pattern = %+v", p)
	}
	if r := l.Authority[0]; r.Precedence != 100 || len(r.Sources) != 1 || r.Sources[0] != "contracts" {
		t.Fatalf("rule = %+v", r)
	}
	w, err := l.Windows()
	if err != nil || w.ReviewLead != 240*time.Hour || w.CriticalGrace != 0 || w.OrdinaryMaxOverdue != 720*time.Hour {
		t.Fatalf("%+v %v", w, err)
	}
}

func Test33AConfigLifecycleRejectsBadSection(t *testing.T) {
	for name, section := range map[string]string{
		"unknown source":  "lifecycle:\n  authority:\n    - {id: r, domain: d, predicate: p, sources: [nope], precedence: 1}\n",
		"bad duration":    "lifecycle:\n  review_lead: soon\n",
		"too short lead":  "lifecycle:\n  review_lead: 1h\n",
		"too long lead":   "lifecycle:\n  review_lead: 26281h\n",
		"zero overdue":    "lifecycle:\n  ordinary_max_overdue: 0s\n",
		"negative grace":  "lifecycle:\n  critical_grace: -1h\n",
		"unknown key":     "lifecycle:\n  claim_patterns:\n    - {id: p, predicate: p, pattern: \"(x)\", regex: y}\n",
		"unknown section": "lifecycle:\n  reviewlead: 240h\n",
	} {
		if _, err := loadYAML(t, base+section); err == nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), "ghp_") {
			t.Errorf("error echoes content")
		}
	}
}
