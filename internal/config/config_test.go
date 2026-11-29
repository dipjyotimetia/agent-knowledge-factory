package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDevTokensRequireExplicitDevMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := []byte(`
http_addr: ":9090"
workspace:
  workspace_id: banking-demo
  display_name: Banking demo
  knowledge_repo: knowledge-factory-demo-knowledge
tokens:
  - token_env: AKF_AGENT_TOKEN
    workspace_id: banking-demo
    role: agent
dev_tokens:
  - token: dev-agent-banking
    workspace_id: banking-demo
    role: agent
`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(key string) string {
		switch key {
		case "AKF_AGENT_TOKEN":
			return "from-env"
		default:
			return ""
		}
	}
	cfg, err := Load(path, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Dev {
		t.Fatal("dev mode enabled without AKF_DEV")
	}
	if len(cfg.Tokens) != 1 || cfg.Tokens[0].Token != "from-env" || cfg.Tokens[0].Role != "agent" {
		t.Fatalf("tokens = %+v", cfg.Tokens)
	}
	lookupDev := func(key string) string {
		if key == "AKF_DEV" {
			return "1"
		}
		return lookup(key)
	}
	cfg, err = Load(path, lookupDev)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Tokens) != 2 {
		t.Fatalf("dev tokens not loaded: %+v", cfg.Tokens)
	}
}

func TestWorkspaceRepositoryAndBranch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := []byte("workspace:\n  knowledge_repo: acme/knowledge\n  default_branch: trunk\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace.KnowledgeOwner != "acme" || cfg.Workspace.KnowledgeRepo != "knowledge" || cfg.Workspace.DefaultBranch != "trunk" {
		t.Fatalf("workspace = %+v", cfg.Workspace)
	}
	cfg, err = Load(path, func(key string) string {
		switch key {
		case "GITHUB_KNOWLEDGE_OWNER":
			return "other"
		case "GITHUB_KNOWLEDGE_REPO":
			return "notes"
		case "AKF_DEFAULT_BRANCH":
			return "release"
		case "AKF_KNOWLEDGE_ROOT":
			return "/knowledge"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace.KnowledgeOwner != "other" || cfg.Workspace.KnowledgeRepo != "notes" || cfg.Workspace.DefaultBranch != "release" || cfg.Workspace.KnowledgeRoot != "/knowledge" {
		t.Fatalf("override = %+v", cfg.Workspace)
	}
	if _, err := Load(path, func(key string) string {
		if key == "AKF_DEFAULT_BRANCH" {
			return "../main"
		}
		return ""
	}); err == nil {
		t.Fatal("expected an invalid branch to fail")
	}
}

func TestLoadRejectsUnknownRole(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("tokens:\n  - token: abc\n    workspace_id: banking-demo\n    role: merge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, func(string) string { return "" }); err == nil {
		t.Fatal("expected unknown role to fail")
	}
}

func TestExperienceConfigDefaultsOffAndValidates(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg, err := Load(write("workspace:\n  workspace_id: banking-demo\n"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Experience.Enabled || cfg.Experience.AllowCorrectionText {
		t.Fatalf("experience must default to off: %+v", cfg.Experience)
	}
	cfg, err = Load(write(`
workspace:
  workspace_id: banking-demo
experience:
  enabled: true
  max_batch_bytes: 4096
  max_events_per_batch: 10
  rate_events_per_minute: 20
  clock_skew: 2m
  retention_days: 7
`), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Experience.Enabled || cfg.Experience.MaxEventsPerBatch != 10 || cfg.Experience.ClockSkew != "2m" || cfg.Experience.RetentionDays != 7 {
		t.Fatalf("experience = %+v", cfg.Experience)
	}
	for _, body := range []string{"max_batch_bytes: -1", "rate_events_per_minute: -5", "clock_skew: banana", "clock_skew: -1m", "clock_skew: 5h"} {
		if _, err := Load(write("workspace:\n  workspace_id: banking-demo\nexperience:\n  "+body+"\n"), func(string) string { return "" }); err == nil {
			t.Errorf("%q accepted", body)
		}
	}
}

// 25-G: the operator identity comes from local configuration and is kept
// apart from every client identity.
func TestOperatorIdentityIsConfiguredAndSeparated(t *testing.T) {
	write := func(operator string) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := "workspace:\n  workspace_id: banking-demo\n  knowledge_repo: k\n" + operator + `
stdio:
  actor_id: local-agent
tokens:
  - token: reviewer-secret
    actor_id: reviewer-bob
    workspace_id: banking-demo
    role: reviewer
`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none := func(string) string { return "" }
	cfg, err := Load(write("operator:\n  actor_id: ops-alice\n"), none)
	if err != nil || cfg.Operator.ActorID != "ops-alice" {
		t.Fatalf("%+v %v", cfg.Operator, err)
	}
	env := func(key string) string {
		switch key {
		case "AKF_OPERATOR_ID":
			return "ops-carol"
		case "AKF_OPERATOR_DATABASE_URL":
			return "postgres://operator@localhost/akf"
		}
		return ""
	}
	if cfg, err = Load(write(""), env); err != nil || cfg.Operator.ActorID != "ops-carol" || cfg.Operator.DatabaseURL == "" {
		t.Fatalf("environment: %+v %v", cfg.Operator, err)
	}
	for name, operator := range map[string]string{
		"token identity":    "operator:\n  actor_id: reviewer-bob\n",
		"stdio identity":    "operator:\n  actor_id: local-agent\n",
		"platform identity": "operator:\n  actor_id: publication\n",
		"malformed":         "operator:\n  actor_id: has space\n",
		"url without id":    "operator:\n  database_url: postgres://x\n",
	} {
		if _, err := Load(write(operator), none); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if cfg, err = Load(write(""), none); err != nil || cfg.Operator.ActorID != "" {
		t.Fatalf("an unconfigured operator must stay empty: %+v %v", cfg.Operator, err)
	}
}
