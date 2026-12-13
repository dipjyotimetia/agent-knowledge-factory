package workflows

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

func TestTransientAbstainOnlyForProviderBudgetAndEnvironmentStops(t *testing.T) {
	for conflicts, want := range map[string]bool{
		"environment-problem:evidence-truncated":            true,
		"model-unavailable:the provider stayed unavailable": true,
		"budget-exhausted:model-calls":                      true,
		"budget-exhausted":                                  true,
		"no-evidence":                                       false,
		"conflicting-sources":                               false,
		"model-unavailable-ish":                             false,
	} {
		if got := transientAbstain([]string{conflicts}); got != want {
			t.Errorf("%q = %v, want %v", conflicts, got, want)
		}
	}
	if transientAbstain(nil) {
		t.Error("no conflicts is not transient")
	}
}

// Only a stop by infrastructure is retried by the drain. A deterministic
// budget stop or a provider refusal would repeat on every attempt.
func TestRetryableAbstainOnlyForOutagesAndWallTime(t *testing.T) {
	for conflicts, want := range map[string]bool{
		"model-unavailable:" + curator.DetailProviderUnavailable: true,
		"budget-exhausted:wall-time":                             true,
		"model-unavailable:" + curator.DetailProviderRefused:     false,
		"budget-exhausted:tokens":                                false,
		"budget-exhausted:model-calls":                           false,
		"budget-exhausted":                                       false,
		"environment-problem:tool-failure":                       false,
		"no-evidence":                                            false,
	} {
		if got := retryableAbstain([]string{conflicts}); got != want {
			t.Errorf("%q = %v, want %v", conflicts, got, want)
		}
	}
}
