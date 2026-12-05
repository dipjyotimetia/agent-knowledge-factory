package workflows

import "testing"

func TestTransientAbstainOnlyForProviderAndBudgetStops(t *testing.T) {
	for conflicts, want := range map[string]bool{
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
