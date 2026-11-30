package config_test

import (
	"strings"
	"testing"
)

// 35-D: execution replay is off unless enabled, there is no default runner, and
// a live runner needs every explicit setting. A bad setting is an error, never a
// silent default.
func Test35DExecutionReplayConfigFailsClosed(t *testing.T) {
	cfg, err := loadYAML(t, base)
	if err != nil || cfg.ExecutionReplay.Enabled || cfg.ExecutionReplay.Set() {
		t.Fatalf("an absent section is on: %+v %v", cfg.ExecutionReplay, err)
	}
	ok := base + "execution_replay:\n  enabled: true\n  dataset: cases.json\n  runner: fixture\n"
	cfg, err = loadYAML(t, ok)
	if err != nil || !cfg.ExecutionReplay.Enabled || cfg.ExecutionReplay.Runner != "fixture" {
		t.Fatalf("%+v %v", cfg.ExecutionReplay, err)
	}
	model := "curation:\n  model: {enabled: true, allow_data_transfer: true}\n"
	live := "execution_replay:\n  enabled: true\n  dataset: cases.json\n  runner: model\n  repetitions: 3\n  pass_threshold: 0.67\n"
	if _, err := loadYAML(t, base+model+live); err != nil {
		t.Fatalf("a complete live configuration: %v", err)
	}
	for name, tc := range map[string]struct{ body, want string }{
		"no dataset":              {base + "execution_replay:\n  enabled: true\n  runner: fixture\n", "dataset"},
		"no runner":               {base + "execution_replay:\n  enabled: true\n  dataset: cases.json\n", "runner"},
		"unknown runner":          {base + "execution_replay:\n  enabled: true\n  dataset: c.json\n  runner: shell\n", "not fixture or model"},
		"bad seed":                {ok + "  seed_policy: random\n", "seed_policy"},
		"too many repetitions":    {ok + "  repetitions: 11\n", "repetitions"},
		"threshold above one":     {ok + "  pass_threshold: 1.5\n", "pass_threshold"},
		"proof without the gate":  {base + "execution_replay:\n  require_proof: true\n", "enabled"},
		"model without threshold": {base + model + "execution_replay:\n  enabled: true\n  dataset: c.json\n  runner: model\n  repetitions: 3\n", "explicit pass_threshold"},
		"model without reps":      {base + model + "execution_replay:\n  enabled: true\n  dataset: c.json\n  runner: model\n  pass_threshold: 0.7\n", "repetitions"},
		"model not enabled":       {base + "execution_replay:\n  enabled: true\n  dataset: c.json\n  runner: model\n  repetitions: 3\n  pass_threshold: 0.7\n", "curation.model.enabled"},
		"model without transfer":  {base + "curation:\n  model: {enabled: true}\n" + live, "allow_data_transfer"},
	} {
		if _, err := loadYAML(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
