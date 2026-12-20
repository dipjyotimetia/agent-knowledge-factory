package main

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
)

func TestReplayPilotUsesOnlyHoldoutAndBoundsCalls(t *testing.T) {
	full, err := replay.LoadDataset(dataset)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := selectReplayCases(full, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(selected.Cases) == 0 || len(selected.Cases) >= len(full.Cases) || full.Digest() == selected.Digest() {
		t.Fatalf("pilot must bind a separate dataset digest")
	}
	for _, c := range selected.Cases {
		if c.Split != replay.SplitHeldOut {
			t.Fatalf("development case %s entered the pilot", c.CaseID)
		}
	}
	f := replayFlags{runner: "model", heldOutOnly: true, repetitions: 2}
	if err := checkReplayBudget(f, len(selected.Cases)); err == nil {
		t.Fatal("a live holdout must have a budget")
	}
	f.maxModelCalls = len(selected.Cases) * 2 * 2 * replay.MaxReservationsPerTrial
	if err := checkReplayBudget(f, len(selected.Cases)); err != nil {
		t.Fatal(err)
	}
	f.maxModelCalls--
	if err := checkReplayBudget(f, len(selected.Cases)); err == nil || !strings.Contains(err.Error(), "needs up to") {
		t.Fatalf("insufficient budget should fail before contacting provider: %v", err)
	}
}
