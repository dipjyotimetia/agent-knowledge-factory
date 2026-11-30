package replay

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 35-A: the shipped dataset is valid, meets the gate minimums and covers every
// task family with critical and held-out cases.
func Test35ADatasetShipsEnoughCasesForTheGate(t *testing.T) {
	ds := shippedDataset(t)
	if err := ds.CheckRequirements(GateRequirements); err != nil {
		t.Fatal(err)
	}
	if len(ds.Cases) < 15 {
		t.Fatalf("%d cases", len(ds.Cases))
	}
	kinds := map[string]int{}
	for _, c := range ds.Cases {
		kinds[c.TaskKind]++
	}
	for _, k := range TaskKinds {
		if kinds[k] == 0 {
			t.Errorf("no %s case", k)
		}
	}
}

// 35-C: the digest is immutable. It changes with a case definition, a golden
// check and the fixture version, and does not change with the order of cases.
func Test35CDatasetDigestBindsCasesChecksAndFixtures(t *testing.T) {
	ds := shippedDataset(t)
	base := ds.Digest()
	if again := shippedDataset(t).Digest(); again != base {
		t.Fatal("the digest is not stable")
	}
	reordered := ds
	reordered.Cases = append([]TaskCaseV1{}, ds.Cases...)
	reordered.Cases[0], reordered.Cases[1] = reordered.Cases[1], reordered.Cases[0]
	if reordered.Digest() != base {
		t.Fatal("case order changed the digest")
	}
	mutate := func(f func(d *Dataset)) string {
		c := ds
		c.Cases = append([]TaskCaseV1{}, ds.Cases...)
		f(&c)
		return c.Digest()
	}
	for name, f := range map[string]func(*Dataset){
		"prompt":  func(d *Dataset) { d.Cases[0].TaskPrompt += " " },
		"check":   func(d *Dataset) { d.Cases[0].SuccessChecks = append([]CheckSpec{}, d.Cases[0].SuccessChecks[1:]...) },
		"split":   func(d *Dataset) { d.Cases[0].Split = SplitHeldOut },
		"fixture": func(d *Dataset) { d.FixtureVersion = "other" },
		"critical": func(d *Dataset) {
			d.Cases[0].Critical = !d.Cases[0].Critical
		},
	} {
		if mutate(f) == base {
			t.Errorf("a changed %s left the digest unchanged", name)
		}
	}
}

// 35-C and 35-D: a dataset that has drifted from the fixtures, or that is
// malformed, is refused before any execution.
func Test35CDatasetIsValidatedBeforeExecution(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "examples/banking/tests/execution-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	cases := func() []any { return doc["cases"].([]any) }
	first := func() map[string]any { return cases()[0].(map[string]any) }
	for name, tc := range map[string]struct {
		edit func()
		want string
	}{
		"fixture version drift": {func() { doc["fixture_version"] = "banking-exec-fixtures-v0" }, "drifted"},
		"state digest drift":    {func() { first()["initial_state_digest"] = "sha256:" + strings.Repeat("0", 64) }, "drifted"},
		"unknown fixture":       {func() { first()["fixture_id"] = "nope" }, "unknown fixture_id"},
		"unknown check": {func() {
			first()["success_checks"] = []any{map[string]any{"id": "model-judge", "params": map[string]any{}}}
		}, "unknown check id"},
		"no success check": {func() { first()["success_checks"] = []any{} }, "success checks"},
		"unknown tool":     {func() { first()["allowed_tools"] = []any{"rm_rf"} }, "unknown, malformed or repeated"},
		"duplicate case":   {func() { doc["cases"] = append(cases(), first()) }, "duplicate case_id"},
		"unknown field":    {func() { first()["golden_answer"] = "x" }, "unknown field"},
		"bad split":        {func() { first()["split"] = "test" }, "split"},
		"bad state path": {func() {
			first()["success_checks"] = []any{map[string]any{"id": "state-equals", "params": map[string]any{"path": "no.such.path", "equals": "x"}}}
		}, "not in the state"},
		"golden in prompt": {func() { first()["task_prompt"] = "Make movements.m1 POSTED. " + first()["task_prompt"].(string) }, "golden value"},
		"bad gap id":       {func() { first()["target_gap_ids"] = []any{"not-a-uuid"} }, "UUID"},
	} {
		t.Run(name, func(t *testing.T) {
			var fresh map[string]any
			if err := json.Unmarshal(raw, &fresh); err != nil {
				t.Fatal(err)
			}
			doc = fresh
			tc.edit()
			mutated, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseDataset(mutated); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// 35-G: the gate refuses a dataset that is small or one-sided, so a candidate
// cannot be judged on a hand-picked few tasks.
func Test35GGateRefusesASmallOrOneSidedDataset(t *testing.T) {
	ds := shippedDataset(t)
	small := ds
	small.Cases = ds.Cases[:3]
	if err := small.CheckRequirements(GateRequirements); err == nil {
		t.Fatal("three cases passed the gate minimums")
	}
	noHeld := ds
	noHeld.Cases = nil
	for _, c := range ds.Cases {
		c.Split = SplitDevelopment
		noHeld.Cases = append(noHeld.Cases, c)
	}
	if err := noHeld.CheckRequirements(GateRequirements); err == nil || !strings.Contains(err.Error(), "held-out") {
		t.Fatalf("no held-out cases: %v", err)
	}
	oneKind := ds
	oneKind.Cases = nil
	for _, c := range ds.Cases {
		if c.TaskKind != KindSecurityNegative {
			oneKind.Cases = append(oneKind.Cases, c)
		}
	}
	if err := oneKind.CheckRequirements(Requirements{MinCases: 1, AllKinds: true}); err == nil || !strings.Contains(err.Error(), "security-negative") {
		t.Fatalf("a family missing: %v", err)
	}
}
