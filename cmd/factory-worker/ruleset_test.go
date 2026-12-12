package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

func TestVerifyForgeDevBypass(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	ctx := context.Background()
	if err := verifyForge(ctx, log, nil, rulesetPolicy{Skip: true}); err == nil || !strings.Contains(err.Error(), "AKF_DEV") {
		t.Fatalf("dev bypass without AKF_DEV: %v", err)
	}
	if err := verifyForge(ctx, log, nil, rulesetPolicy{Skip: true, Dev: true}); err != nil {
		t.Fatal(err)
	}
	if err := verifyForge(ctx, log, nil, rulesetPolicy{}); err == nil || !strings.Contains(err.Error(), "GitHub") {
		t.Fatalf("missing forge: %v", err)
	}
}

// The policy comes from the loaded configuration: AKF_REQUIRE_BRANCH_RULESET=0
// with AKF_DEV skips the check, and anything else keeps it on.
func TestRulesetPolicyFromConfig(t *testing.T) {
	load := func(env map[string]string) config.Config {
		t.Helper()
		cfg, err := config.Load("", func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if p := rulesetPolicyOf(load(nil)); p.Skip || p.Dev {
		t.Fatalf("default policy %+v", p)
	}
	if p := rulesetPolicyOf(load(map[string]string{"AKF_REQUIRE_BRANCH_RULESET": "false"})); p.Skip {
		t.Fatal("only 0 turns the check off")
	}
	if p := rulesetPolicyOf(load(map[string]string{"AKF_REQUIRE_BRANCH_RULESET": "0", "AKF_DEV": "1", "AKF_AUTO_MERGE_KILL": "1"})); !p.Skip || !p.Dev || !p.Killed {
		t.Fatalf("dev bypass policy %+v", p)
	}
}
