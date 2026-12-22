package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDatabaseAndHTTPTimeouts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	body := []byte("database:\n  max_conns: 4\n  statement_timeout: 2s\nhttp:\n  read_timeout: 5s\n  request_timeout: 6s\n")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.MaxConns != 4 || cfg.Database.StatementTimeout != 2*time.Second || cfg.HTTP.ReadTimeout != 5*time.Second || cfg.HTTP.RequestTimeout != 6*time.Second {
		t.Fatalf("yaml %+v %+v", cfg.Database, cfg.HTTP)
	}
	cfg, err = Load(path, func(key string) string {
		switch key {
		case "AKF_DB_MAX_CONNS":
			return "12"
		case "AKF_DB_STATEMENT_TIMEOUT":
			return "1s"
		case "AKF_HTTP_READ_TIMEOUT":
			return "9s"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.MaxConns != 12 || cfg.Database.StatementTimeout != time.Second || cfg.HTTP.ReadTimeout != 9*time.Second {
		t.Fatalf("env %+v %+v", cfg.Database, cfg.HTTP)
	}
	defaults, err := Load("", func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Database.MaxConns != 8 || defaults.Database.StatementTimeout != 15*time.Second || defaults.HTTP.ReadTimeout != 30*time.Second || defaults.HTTP.RequestTimeout != 30*time.Second {
		t.Fatalf("defaults %+v %+v", defaults.Database, defaults.HTTP)
	}
	defaults.ApplyWorkerDatabaseDefaults()
	if defaults.Database.StatementTimeout != WorkerStatementTimeout {
		t.Fatalf("worker timeout %s", defaults.Database.StatementTimeout)
	}
	explicit, err := Load("", func(key string) string {
		if key == "AKF_DB_STATEMENT_TIMEOUT" {
			return "0"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	explicit.ApplyWorkerDatabaseDefaults()
	if explicit.Database.StatementTimeout != 0 {
		t.Fatalf("explicit 0 must be kept, got %s", explicit.Database.StatementTimeout)
	}
	if _, err := Load("", func(key string) string {
		if key == "AKF_DB_MAX_CONNS" {
			return "1"
		}
		return ""
	}); err == nil {
		t.Fatal("invalid max conns accepted")
	}
	if _, err := Load("", func(key string) string {
		if key == "AKF_HTTP_READ_TIMEOUT" {
			return "nope"
		}
		return ""
	}); err == nil {
		t.Fatal("invalid duration accepted")
	}
}

func TestTokenStrengthAndMissingEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "workspace:\n  workspace_id: banking-demo\ntokens:\n  - token: short-token\n    workspace_id: banking-demo\n    role: agent\n  - token_env: AKF_MISSING_TOKEN\n    workspace_id: banking-demo\n    role: curator\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "inline") || !strings.Contains(err.Error(), "token_env") {
		t.Fatalf("inline token outside dev err = %v", err)
	}
	// A token_env value is still held to the minimum length outside dev.
	envPath := filepath.Join(t.TempDir(), "config.yaml")
	envBody := "workspace:\n  workspace_id: banking-demo\ntokens:\n  - token_env: AKF_SHORT_TOKEN\n    workspace_id: banking-demo\n    role: agent\n"
	if err := os.WriteFile(envPath, []byte(envBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(envPath, func(key string) string {
		if key == "AKF_SHORT_TOKEN" {
			return "short-token"
		}
		return ""
	}); err == nil || !strings.Contains(err.Error(), "shorter than 32") {
		t.Fatalf("short env token err = %v", err)
	}
	cfg, err := Load(path, func(key string) string {
		if key == "AKF_DEV" {
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Tokens) != 1 || cfg.Tokens[0].Token != "short-token" {
		t.Fatalf("dev tokens %+v", cfg.Tokens)
	}
	found := false
	for _, warning := range cfg.Warnings {
		if strings.Contains(warning, "banking-demo/curator") && strings.Contains(warning, "AKF_MISSING_TOKEN is unset") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings %+v", cfg.Warnings)
	}
}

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
			return "from-env-token-0123456789abcdefx"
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
	if len(cfg.Tokens) != 1 || cfg.Tokens[0].Token != "from-env-token-0123456789abcdefx" || cfg.Tokens[0].Role != "agent" {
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

func TestLoadRejectsUnknownYAMLKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("workspace:\n  workspace_id: banking-demo\n  dispaly_name: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), "dispaly_name") {
		t.Fatalf("expected unknown key error, got %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(empty, func(k string) string {
		if k == "AKF_WORKSPACE_ID" {
			return "banking-demo"
		}
		return ""
	}); err != nil {
		t.Fatalf("empty file: %v", err)
	}
}

func TestBankingExampleConfigParses(t *testing.T) {
	if _, err := Load("../../examples/banking/config.yaml", func(string) string { return "" }); err != nil {
		t.Fatal(err)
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
  - token_env: AKF_REVIEWER_TOKEN
    actor_id: reviewer-bob
    workspace_id: banking-demo
    role: reviewer
`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none := func(key string) string {
		if key == "AKF_REVIEWER_TOKEN" {
			return "reviewer-secret-0123456789abcdef"
		}
		return ""
	}
	cfg, err := Load(write("operator:\n  actor_id: ops-alice\n"), none)
	if err != nil || cfg.Operator.ActorID != "ops-alice" {
		t.Fatalf("%+v %v", cfg.Operator, err)
	}
	env := func(key string) string {
		switch key {
		case "AKF_REVIEWER_TOKEN":
			return "reviewer-secret-0123456789abcdef"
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

// 27: discovery is off by default, needs experience ingestion, and every bound
// rejects out-of-range values instead of silently clamping them.
func TestLearningConfigDefaultsOffAndValidates(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none := func(string) string { return "" }
	cfg, err := Load(write("workspace:\n  workspace_id: banking-demo\n"), none)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Learning.DiscoveryEnabled {
		t.Fatal("learning discovery must default to off")
	}
	interval, window, grace := cfg.Learning.Intervals()
	if interval != 15*time.Minute || window != 7*24*time.Hour || grace != 24*time.Hour {
		t.Fatalf("defaults = %v %v %v", interval, window, grace)
	}
	cfg, err = Load(write(`
workspace:
  workspace_id: banking-demo
experience:
  enabled: true
learning:
  discovery_enabled: true
  interval: 30m
  window: 72h
  threshold: 4
  correction_threshold: 3
  min_distinct_actors: 2
  max_candidates_per_scan: 50
  max_new_gaps_per_day: 5
`), none)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Learning
	if !l.DiscoveryEnabled || l.Threshold != 4 || l.CorrectionThreshold != 3 || l.MinDistinctActors != 2 || l.MaxNewGapsPerDay != 5 {
		t.Fatalf("learning = %+v", l)
	}
	if interval, window, _ = l.Intervals(); interval != 30*time.Minute || window != 72*time.Hour {
		t.Fatalf("intervals = %v %v", interval, window)
	}
	for _, body := range []string{"threshold: 1", "threshold: 101", "correction_threshold: 1", "interval: 10s", "interval: 48h", "interval: soon",
		"window: 30m", "window: 800h", "expiry_grace: -1h", "min_distinct_actors: -1",
		"max_candidates_per_scan: 101", "max_new_gaps_per_day: 21", "max_new_gaps_per_day: -1"} {
		if _, err := Load(write("workspace:\n  workspace_id: banking-demo\nexperience:\n  enabled: true\nlearning:\n  "+body+"\n"), none); err == nil {
			t.Errorf("%q accepted", body)
		}
	}
	if _, err := Load(write("workspace:\n  workspace_id: banking-demo\nlearning:\n  discovery_enabled: true\n"), none); err == nil {
		t.Error("discovery without experience ingestion accepted")
	}
}

// 27-F: the detector identity belongs to the platform. No client credential,
// stdio binding, trace owner or operator can claim it.
func TestDetectorIdentityCannotBeClaimedByClients(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none := func(string) string { return "" }
	for name, body := range map[string]string{
		"stdio":    "stdio:\n  actor_id: detector\n",
		"operator": "traces:\n  operator_actor_id: Detector\n",
		"owner":    "traces:\n  run_owners:\n    run-1: detector\n",
	} {
		if _, err := Load(write("workspace:\n  workspace_id: banking-demo\n"+body), none); err == nil {
			t.Errorf("%s: detector identity accepted", name)
		}
	}
	if _, err := Load(write("workspace:\n  workspace_id: banking-demo\noperator:\n  actor_id: detector\n"), none); err == nil {
		t.Error("operator took the detector identity")
	}
	if _, err := Load(write("workspace:\n  workspace_id: banking-demo\nstdio:\n  actor_id: qe-agent\n"), none); err != nil {
		t.Errorf("ordinary actor rejected: %v", err)
	}
}

func Test28CurationSettingsAreValidated(t *testing.T) {
	for name, c := range map[string]Curation{
		"negative limit":  {MaxToolSteps: -1},
		"bad wall":        {MaxWallTime: "soon"},
		"tiny wall":       {MaxWallTime: "10ms"},
		"absolute prefix": {AllowedPaths: []string{"/etc"}},
		"traversal":       {AllowedPaths: []string{"a/../b"}},
		"hidden":          {AllowedPaths: []string{".git/"}},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	ok := Curation{MaxWallTime: "90s", AllowedPaths: []string{"runbooks/", "skills/"}, Model: &ModelConfig{Enabled: true}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if d, _ := ok.WallTime(); d != 90*time.Second {
		t.Fatalf("wall = %s", d)
	}
}

// 31-C: source configuration is validated before any connector is built.
func Test31CSourceConfigValidation(t *testing.T) {
	good := Source{ID: "kb", Provider: "github", Owner: "o", Repo: "r", PinSHA: strings.Repeat("a", 40), CredentialRef: "env:GITHUB_READONLY_TOKEN"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	if good.SourceMode() != "pinned" || good.WorkspaceShareable {
		t.Fatal("a source must default to pinned and not shareable")
	}
	for name, mutate := range map[string]func(*Source){
		"pin and tracked ref":           func(s *Source) { s.Mode, s.TrackedRef = "tracked", "main" },
		"tracked without a ref":         func(s *Source) { s.PinSHA, s.Mode = "", "tracked" },
		"ref in pinned mode":            func(s *Source) { s.PinSHA, s.TrackedRef = "", "main" },
		"unknown mode":                  func(s *Source) { s.Mode = "streaming" },
		"bad id":                        func(s *Source) { s.ID = "Has Space" },
		"literal credential":            func(s *Source) { s.CredentialRef = "ghp_abcdefghijklmnopqrstuvwxyz0123456789" },
		"credentials in base_url":       func(s *Source) { s.BaseURL = "https://user:pw@api.github.com" },
		"ttl below the minimum":         func(s *Source) { s.PermissionTTL = "1s" },
		"poll below the minimum":        func(s *Source) { s.PollInterval = "5s" },
		"negative limit":                func(s *Source) { s.MaxRequests = -1 },
		"bad attestation expiry":        func(s *Source) { s.ShareableUntil = "next week" },
		"pin on a provider without one": func(s *Source) { s.Provider = "notion" },
	} {
		src := good
		mutate(&src)
		if err := src.Validate(); err == nil {
			t.Errorf("%s validated", name)
		}
	}
	notion := Source{ID: "wiki", Provider: "notion", WorkspaceShareable: true}
	if err := notion.Validate(); err == nil {
		t.Fatal("a shareable Notion source without an attestation expiry validated")
	}
	notion.ShareableUntil = "2099-01-01T00:00:00Z"
	if err := notion.Validate(); err != nil {
		t.Fatal(err)
	}
	// Limits are clamped to hard ceilings.
	big := Source{MaxRequests: 1 << 30, MaxBytes: 1 << 30, MaxChanges: 1 << 30}
	if big.RequestLimit() != SourceHardMaxRequests || big.ByteLimit() != SourceHardMaxBytes || big.ChangeLimit() != SourceHardMaxChanges {
		t.Fatalf("limits are not clamped: %d %d %d", big.RequestLimit(), big.ByteLimit(), big.ChangeLimit())
	}
	// A duplicate id fails the load.
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte("sources:\n  - {id: a, provider: github}\n  - {id: a, provider: github}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, func(string) string { return "" }); err == nil {
		t.Fatal("duplicate source ids loaded")
	}
}

func TestSharePointRequiresTrackedMode(t *testing.T) {
	sp := Source{ID: "sp", Provider: "sharepoint", TenantID: "11111111-1111-1111-1111-111111111111", ClientID: "22222222-2222-2222-2222-222222222222",
		SiteHost: "contoso.sharepoint.com", SitePath: "/sites/kb", CredentialRef: "env:SP_SECRET"}
	err := sp.Validate()
	if err == nil || !strings.Contains(err.Error(), "tracked") {
		t.Fatalf("pinned sharepoint validated: %v", err)
	}
	sp.Mode = "tracked"
	if err := sp.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestFeedbackConfigIsBounded(t *testing.T) {
	if err := (Feedback{ModelClassifier: true, ModelMaxCalls: FeedbackMaxModelCalls}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{-1, FeedbackMaxModelCalls + 1} {
		if err := (Feedback{ModelMaxCalls: n}).Validate(); err == nil {
			t.Fatalf("model_max_calls %d was accepted", n)
		}
	}
}

// 32-B: config bounds the data-access review grace at load. The contract
// policy and its operator tools are checked by runtime.DataAccessPolicy (see
// internal/runtime/policy_test.go).
func Test32DataAccessGraceConfig(t *testing.T) {
	load := func(body string) (Config, error) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("workspace:\n  workspace_id: w\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path, func(string) string { return "" })
	}
	cfg, err := load("data_access:\n  review_grace: 720h\n  tools:\n    - {name: bank.lookup, permissions: [lookup-read]}\n")
	if err != nil {
		t.Fatal(err)
	}
	if grace, err := cfg.DataAccess.Grace(); err != nil || grace != 720*time.Hour || len(cfg.DataAccess.Tools) != 1 {
		t.Fatalf("grace = %v err=%v tools=%+v", grace, err, cfg.DataAccess.Tools)
	}
	if cfg, err = load(""); err != nil {
		t.Fatal(err)
	}
	if grace, err := cfg.DataAccess.Grace(); err != nil || grace != 0 {
		t.Fatalf("the default grace = %v err=%v", grace, err)
	}
	for name, body := range map[string]string{
		"no grace":      "data_access:\n  review_grace: 1h\n",
		"endless grace": "data_access:\n  review_grace: 99999h\n",
		"not a grace":   "data_access:\n  review_grace: soon\n",
		"unknown key":   "data_access:\n  review_grase: 720h\n",
	} {
		if _, err := load(body); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// 30: procedure mining is off by default, needs discovery, and rejects every
// out-of-range value and every privileged tool instead of clamping or allowing it.
func TestProcedureMiningConfigDefaultsOffAndValidates(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none := func(string) string { return "" }
	cfg, err := Load(write("workspace:\n  workspace_id: banking-demo\n"), none)
	if err != nil {
		t.Fatal(err)
	}
	if opts := cfg.Learning.Procedure(); opts.Enabled || opts.MinRuns != 3 || opts.Window != 14*24*time.Hour || opts.PerDay != 5 || len(opts.Tools) != 0 {
		t.Fatalf("defaults = %+v", opts)
	}
	const head = "workspace:\n  workspace_id: banking-demo\nexperience:\n  enabled: true\nlearning:\n  discovery_enabled: true\n"
	cfg, err = Load(write(head+`  procedure_mining_enabled: true
  procedure_min_runs: 4
  procedure_window: 72h
  procedure_max_candidates_per_day: 2
  procedure_tools:
    - name: Validate-Event-Schema
      aliases: [avro_validate]
      purpose: validate-schema
      params_schema: movement-event-v1
`), none)
	if err != nil {
		t.Fatal(err)
	}
	opts := cfg.Learning.Procedure()
	if !opts.Enabled || opts.MinRuns != 4 || opts.Window != 72*time.Hour || opts.PerDay != 2 || len(opts.Tools) != 1 {
		t.Fatalf("configured = %+v", opts)
	}
	if NormalizeToolName("Validate-Event-Schema") != "validate_event_schema" || NormalizeToolName("  go test ") != "go_test" {
		t.Fatal("tool names are not normalised")
	}
	if _, err = Load(write("workspace:\n  workspace_id: banking-demo\nlearning:\n  procedure_mining_enabled: true\n"), none); err == nil {
		t.Fatal("procedure mining without discovery was accepted")
	}
	for _, body := range []string{
		"procedure_min_runs: 1", "procedure_min_runs: 101", "procedure_window: 30m", "procedure_window: 800h", "procedure_window: soon",
		"procedure_max_candidates_per_day: 21", "procedure_max_candidates_per_day: -1",
		"procedure_tools:\n    - name: delete_rows",
		"procedure_tools:\n    - name: run_tests\n      aliases: [export-all]",
		"procedure_tools:\n    - name: run_tests\n    - name: other\n      aliases: [run-tests]",
		"procedure_tools:\n    - name: \"!!\"",
		"procedure_tools:\n    - name: run_tests\n      purpose: \"not an id!\"",
	} {
		if _, err := Load(write(head+"  "+body+"\n"), none); err == nil {
			t.Errorf("%q was accepted", body)
		}
	}
}

// The environment switches share one parser: AKF_PAUSE_INTAKE accepts the
// same values as AKF_DEV, and a value that is neither on nor off stops Load
// instead of being read as off.
func TestLoadSwitches(t *testing.T) {
	env := func(kv map[string]string) Lookup { return func(k string) string { return kv[k] } }
	defaults, err := Load("", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Switches != (Switches{MigrateOnStart: true, CurationInterval: DefaultCurationInterval}) {
		t.Fatalf("defaults = %+v", defaults.Switches)
	}
	set, err := Load("", env(map[string]string{
		"AKF_PAUSE_INTAKE": "true", "AKF_AUTO_MERGE_KILL": "ON", "AKF_MIGRATE_ON_START": "0", "CURATION_INTERVAL": "90m",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if set.Switches != (Switches{PauseIntake: true, AutoMergeKill: true, CurationInterval: 90 * time.Minute}) {
		t.Fatalf("set = %+v", set.Switches)
	}
	for _, kv := range []map[string]string{
		{"AKF_PAUSE_INTAKE": "paused"},
		{"AKF_AUTO_MERGE_KILL": "2"},
		{"AKF_MIGRATE_ON_START": "maybe"},
		{"CURATION_INTERVAL": "nope"},
		{"CURATION_INTERVAL": "-1h"},
	} {
		_, err := Load("", env(kv))
		if err == nil {
			t.Fatalf("%v was accepted", kv)
		}
		for name, value := range kv {
			if !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), value) {
				t.Fatalf("%v: error %q must name the variable and not the value", kv, err)
			}
		}
	}
	for value, want := range map[string]bool{"1": true, "yes": true, " True ": true, "": false, "0": false, "garbage": false} {
		if Truthy(value) != want {
			t.Fatalf("Truthy(%q) != %v", value, want)
		}
	}
}

func TestListenAddressHonoursPort(t *testing.T) {
	env := func(vals map[string]string) Lookup {
		return func(k string) string { return vals[k] }
	}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, ":8080"},
		{"platform port", map[string]string{"PORT": "9090"}, ":9090"},
		{"explicit address wins", map[string]string{"PORT": "9090", "AKF_HTTP_ADDR": "127.0.0.1:7000"}, "127.0.0.1:7000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load("", env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.HTTPAddr != tc.want {
				t.Fatalf("HTTPAddr = %q, want %q", cfg.HTTPAddr, tc.want)
			}
		})
	}
}

func TestInlineConfigYAML(t *testing.T) {
	inline := "workspace:\n  workspace_id: inline-ws\nhttp_addr: \":7070\"\n"
	cfg, err := Load("", func(k string) string {
		if k == "AKF_CONFIG_YAML" {
			return inline
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workspace.ID != "inline-ws" || cfg.HTTPAddr != ":7070" {
		t.Fatalf("inline config not applied: workspace %q addr %q", cfg.Workspace.ID, cfg.HTTPAddr)
	}
	if _, err := Load("", func(k string) string {
		if k == "AKF_CONFIG_YAML" {
			return "no_such_key: 1\n"
		}
		return ""
	}); err == nil {
		t.Fatal("unknown key in AKF_CONFIG_YAML was accepted")
	}
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(inline), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, func(k string) string {
		if k == "AKF_CONFIG_YAML" {
			return inline
		}
		return ""
	}); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("file and inline config together: err = %v", err)
	}
}

func TestDatabasePreflightSwitch(t *testing.T) {
	none := func(string) string { return "" }
	cfg, err := Load("", none)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.Preflight {
		t.Fatal("preflight must be off by default")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("database:\n  preflight: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(path, none); err != nil || !cfg.Database.Preflight {
		t.Fatalf("file preflight = %v, %v", cfg.Database.Preflight, err)
	}
	// The environment wins over the file.
	if cfg, err = Load(path, func(key string) string {
		if key == "AKF_DB_PREFLIGHT" {
			return "0"
		}
		return ""
	}); err != nil || cfg.Database.Preflight {
		t.Fatalf("env preflight = %v, %v", cfg.Database.Preflight, err)
	}
	if _, err := Load("", func(key string) string {
		if key == "AKF_DB_PREFLIGHT" {
			return "maybe"
		}
		return ""
	}); err == nil || !strings.Contains(err.Error(), "AKF_DB_PREFLIGHT") {
		t.Fatalf("invalid preflight err = %v", err)
	}
}

func TestKnowledgeDirSelectsLocalModeAlone(t *testing.T) {
	ws, err := resolveWorkspace(Workspace{ID: "w", KnowledgeDir: "kb"}, func(string) string { return "" })
	if err != nil || !ws.Local() || ws.KnowledgeRepo != LocalKnowledgeRepo {
		t.Fatalf("local mode: %+v %v", ws, err)
	}
	if _, err := resolveWorkspace(Workspace{ID: "w", KnowledgeDir: "kb", KnowledgeRepo: "acme/kb"}, func(string) string { return "" }); err == nil {
		t.Fatal("knowledge_dir with a knowledge repository must be refused")
	}
	lookup := func(name string) string {
		if name == "AKF_KNOWLEDGE_DIR" {
			return "kb"
		}
		return ""
	}
	if _, err := resolveWorkspace(Workspace{ID: "w", KnowledgeOwner: "acme", KnowledgeRepo: "kb"}, lookup); err == nil {
		t.Fatal("AKF_KNOWLEDGE_DIR with a knowledge repository must be refused")
	}
}

// A source is identified by its id, and a pinned GitHub source by its commit.
func TestSourceNeedsAnIDAndAPin(t *testing.T) {
	pin := strings.Repeat("a", 40)
	for name, src := range map[string]Source{
		"no id":  {Provider: "github", Owner: "o", Repo: "r", PinSHA: pin},
		"no pin": {ID: "contracts", Provider: "github", Owner: "o", Repo: "r"},
	} {
		if err := src.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := (Source{ID: "contracts", Provider: "github", Owner: "o", Repo: "r", PinSHA: pin}).Validate(); err != nil {
		t.Fatal(err)
	}
}
