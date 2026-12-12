package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

const policyBase = "workspace: {workspace_id: demo}\nsources:\n  - {id: contracts, provider: github, owner: a, repo: b, pin_sha: 0123456789012345678901234567890123456789}\n"

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadPolicyConfig(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	return LoadConfig(writeConfig(t, body), env(nil))
}

// 33-A: the lifecycle section is optional, validated and versioned. A
// workspace without it keeps the unconfigured policy.
func Test33ALifecyclePolicyFromConfig(t *testing.T) {
	cfg, err := loadPolicyConfig(t, policyBase)
	if err != nil {
		t.Fatal(err)
	}
	pol, err := LifecyclePolicy(cfg.Lifecycle)
	if err != nil || pol.Configured || pol.Lead().Hours() != 336 {
		t.Fatalf("%+v %v", pol, err)
	}
	cfg, err = loadPolicyConfig(t, policyBase+`lifecycle:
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
	pol, err = LifecyclePolicy(cfg.Lifecycle)
	if err != nil || !pol.Configured || pol.Lead().Hours() != 240 || pol.Version() == "" || len(pol.Patterns) != 1 || pol.Patterns[0].Regexp() == nil ||
		len(pol.Authority) != 1 || len(pol.GraphStopEntities) != 1 {
		t.Fatalf("%+v %v", pol, err)
	}
}

// A section that config.Load accepts but the lifecycle or data-access domain
// rejects still fails in LoadConfig, with the message config.Load used to
// return. Errors that config owns fail in both.
func TestLoadConfigChecksDomainPolicies(t *testing.T) {
	for name, tc := range map[string]struct {
		section    string
		configOnly bool   // config.Load alone rejects it
		prefix     string // start of the LoadConfig error
	}{
		"unknown source":     {"lifecycle:\n  authority:\n    - {id: r, domain: d, predicate: p, sources: [nope], precedence: 1}\n", true, "lifecycle authority rule r names source"},
		"no precedence":      {"lifecycle:\n  authority:\n    - {id: r, domain: d, predicate: p, sources: [contracts]}\n", false, "lifecycle: authority rule"},
		"no capture":         {"lifecycle:\n  claim_patterns:\n    - {id: p, predicate: p, pattern: \"x\"}\n", false, "lifecycle: claim pattern p"},
		"bad duration":       {"lifecycle:\n  review_lead: soon\n", true, "lifecycle.review_lead must be"},
		"too short lead":     {"lifecycle:\n  review_lead: 1h\n", true, "lifecycle.review_lead must be"},
		"bad owner":          {"lifecycle:\n  default_owner: \"a b\"\n", false, "lifecycle: "},
		"bad owner rule":     {"lifecycle:\n  owners:\n    - {prefix: \"../x\", owner: o}\n", false, "lifecycle: "},
		"negative grace":     {"lifecycle:\n  critical_grace: -1h\n", true, "lifecycle.critical_grace must be"},
		"bad stop entity":    {"lifecycle:\n  graph_stop_entities: [\"a b\"]\n", false, "lifecycle: "},
		"write tool":         {"data_access:\n  tools:\n    - {name: bank.delete, permissions: [lookup-read]}\n", false, "data_access.tools: "},
		"write permission":   {"data_access:\n  tools:\n    - {name: bank.lookup, permissions: [lookup-write]}\n", false, "data_access.tools: "},
		"no permission":      {"data_access:\n  tools:\n    - {name: bank.lookup, permissions: []}\n", false, "data_access.tools: "},
		"not a logical name": {"data_access:\n  tools:\n    - {name: 'http://x', permissions: [lookup-read]}\n", false, "data_access.tools: "},
		"duplicate":          {"data_access:\n  tools:\n    - {name: bank.lookup, permissions: [lookup-read]}\n    - {name: bank.lookup, permissions: [lookup-read]}\n", false, "data_access.tools: "},
		"no grace":           {"data_access:\n  review_grace: 1h\n", true, "data_access.review_grace must be"},
		"endless grace":      {"data_access:\n  review_grace: 99999h\n", true, "data_access.review_grace must be"},
	} {
		path := writeConfig(t, policyBase+tc.section)
		_, err := LoadConfig(path, env(nil))
		if err == nil {
			t.Errorf("%s was accepted", name)
			continue
		}
		if !strings.HasPrefix(err.Error(), tc.prefix) {
			t.Errorf("%s: error %q does not start with %q", name, err, tc.prefix)
		}
		if _, plainErr := config.Load(path, env(nil)); (plainErr != nil) != tc.configOnly {
			t.Errorf("%s: config.Load error = %v, want rejected=%v", name, plainErr, tc.configOnly)
		}
	}
}

// 32-B: the data-access policy is optional, read-only and bounded. An operator
// registers logical tools only for the "other" provider.
func Test32DataAccessPolicyFromConfig(t *testing.T) {
	cfg, err := loadPolicyConfig(t, policyBase+"data_access:\n  review_grace: 720h\n  tools:\n    - {name: bank.lookup, permissions: [lookup-read]}\n")
	if err != nil {
		t.Fatal(err)
	}
	pol, err := DataAccessPolicy(cfg.DataAccess)
	if err != nil || pol.ReviewGrace != 720*time.Hour || len(pol.OperatorTools) != 1 || pol.OperatorTools[0].Provider != "other" {
		t.Fatalf("policy = %+v err=%v", pol, err)
	}
	if pol, err = DataAccessPolicy(config.DataAccess{}); err != nil || pol.ReviewGrace != 0 || len(pol.OperatorTools) != 0 {
		t.Fatalf("the default policy has operator state: %+v err=%v", pol, err)
	}
}

func TestRetentionPolicyFromConfig(t *testing.T) {
	if p := RetentionPolicy(config.Retention{}); p.DisableReleasePruning || p.DisableEmbeddingPurge || p.KeepReleases != 0 {
		t.Fatalf("defaults = %+v", p)
	}
	off, on := false, true
	p := RetentionPolicy(config.Retention{Classes: map[string]int{"query_logs": 14}, KeepReleases: 3, ReleasePruning: &off, EmbeddingPurge: &on})
	if !p.DisableReleasePruning || p.DisableEmbeddingPurge || p.KeepReleases != 3 || p.Days("query_logs", 30) != 14 || p.Days("traces", 30) != 30 {
		t.Fatalf("policy = %+v", p)
	}
	if p := RetentionPolicy(config.Retention{EmbeddingPurge: &off}); p.DisableReleasePruning || !p.DisableEmbeddingPurge {
		t.Fatalf("policy = %+v", p)
	}
}

// config validates the retention section without importing the storage
// package, against its own copy of the class names and bounds. Both must
// accept and reject the same sections with the same message.
func TestRetentionValidationMatchesStorage(t *testing.T) {
	cases := []config.Retention{{}, {KeepReleases: -1}, {KeepReleases: 1000}, {KeepReleases: 1001}, {Classes: map[string]int{"audit_events": 1}}}
	for _, class := range postgres.RetentionClasses() {
		for _, days := range []int{-1, 0, 1, postgres.MaxRetentionDays, postgres.MaxRetentionDays + 1} {
			cases = append(cases, config.Retention{Classes: map[string]int{class: days}})
		}
	}
	for _, r := range cases {
		got, want := fmt.Sprint(r.Validate()), fmt.Sprint(RetentionPolicy(r).Validate())
		if got != want {
			t.Errorf("%+v: config says %s, storage says %s", r, got, want)
		}
	}
}

// The release policy digest marshals config.Lifecycle, whose claim patterns
// and authority rules are config's own types. The digest of a fixed
// configuration is pinned so a change of field names or JSON tags, which would
// change the digest of every installed release, fails here. The lifecycle
// policy version is pinned for the same reason.
func TestReleasePolicyDigestIsStable(t *testing.T) {
	cfg := config.Config{
		Sources:    []config.Source{{ID: "contracts", Provider: "github", Owner: "a", Repo: "b"}},
		Curation:   config.Curation{Rules: []string{"rule one"}},
		DataAccess: config.DataAccess{ReviewGrace: "720h", Tools: []config.DataAccessTool{{Name: "bank.lookup", Permissions: []string{"lookup-read"}}}},
		Lifecycle: config.Lifecycle{DefaultOwner: "platform", ReviewLead: "240h", CriticalTypes: []string{"policy"},
			Owners: []config.LifecycleOwner{{Prefix: "banking/", Owner: "payments"}},
			ClaimPatterns: []config.LifecycleClaimPattern{
				{ID: "dedupe", Predicate: "dedupe-key", Pattern: "by `([a-z]+)`", Domain: "banking", Normalize: "lower"},
				{ID: "plain", Predicate: "p", Pattern: "(x)"},
			},
			Authority:        []config.LifecycleAuthorityRule{{ID: "r1", Domain: "banking", Predicate: "dedupe-key", Sources: []string{"contracts"}, Precedence: 100}},
			StructuredClaims: true, GraphStopEntities: []string{"customer"}},
	}
	digest, err := releasePolicyDigest(cfg)
	if err != nil || digest != "a46f98fa45027d948d5add8c4afde732e885cef96d710416ae5ce349173551b3" {
		t.Fatalf("release policy digest = %s, %v", digest, err)
	}
	pol, err := LifecyclePolicy(cfg.Lifecycle)
	if err != nil || pol.Version() != "2c00e4ce7bcb2056" {
		t.Fatalf("lifecycle policy version = %s, %v", pol.Version(), err)
	}
}
