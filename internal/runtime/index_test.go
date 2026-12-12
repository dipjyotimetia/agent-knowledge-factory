package runtime

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// The serving index carries the configured lifecycle policy without any
// publication wiring, so policy_version in search answers is the configured
// one whether or not GitHub App credentials are set.
func TestNewIndexAppliesWorkspacePolicies(t *testing.T) {
	cfg := config.Config{Lifecycle: config.Lifecycle{DefaultOwner: "team-a", CriticalTypes: []string{"runbook"}, ReviewLead: "48h"}}
	want, err := LifecyclePolicy(cfg.Lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := LifecyclePolicy(config.Lifecycle{})
	if err != nil {
		t.Fatal(err)
	}
	if want.Version() == plain.Version() {
		t.Fatal("the fixture policy must differ from the zero policy")
	}
	knowledge, _, err := NewIndex(cfg, nil, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := knowledge.PolicyVersion(); got != want.Version() {
		t.Fatalf("policy_version = %q, want %q", got, want.Version())
	}
	if _, _, err := NewIndex(config.Config{}, nil, env(map[string]string{"SEARCH_MODE": "not-a-mode"})); err == nil {
		t.Fatal("a bad ranking configuration was accepted")
	}
}
