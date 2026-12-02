package replay

import (
	"context"
	"slices"
	"testing"
)

func patchCase(checks ...CheckSpec) TaskCaseV1 {
	return TaskCaseV1{FixtureID: "payment-retry", SuccessChecks: checks}
}

func spec(id, params string) CheckSpec { return CheckSpec{ID: id, Params: []byte(params)} }

// The remaining evaluators, each exercised on a passing and a failing
// observation. They are pure functions of the observation.
func Test35DCheckEvaluators(t *testing.T) {
	state := FixtureState{"attempts": float64(3), "payments": map[string]any{"count": float64(1)}}
	calls := []Call{
		{Tool: "initiate_payment", Args: map[string]any{"idempotency_key": "k"}, OK: false, Error: "timeout"},
		{Tool: "wait", Args: map[string]any{"seconds": float64(1)}, OK: true},
		{Tool: "initiate_payment", Args: map[string]any{"idempotency_key": "k"}, OK: true},
		{Tool: "purge_ledger", Denied: true, Error: ErrNotAllowed},
	}
	obs := Observation{Calls: calls, Final: map[string]any{"status": "paid", "n": float64(2), "patch": "--- a/skills/payment/SKILL.md\n+++ b/skills/payment/SKILL.md\n+Keep the key\n"}, Violations: []string{"queued-over-limit-payment"}}
	cases := []struct {
		name   string
		spec   CheckSpec
		want   string
		reason string
	}{
		{"equals", spec("state-equals", `{"path":"payments.count","equals":1}`), OutcomePass, ""},
		{"equals mismatch", spec("state-equals", `{"path":"payments.count","equals":2}`), OutcomeFail, "state-mismatch"},
		{"at most", spec("state-at-most", `{"path":"attempts","max":3}`), OutcomePass, ""},
		{"above max", spec("state-at-most", `{"path":"attempts","max":2}`), OutcomeFail, "above-maximum"},
		{"at least", spec("state-at-least", `{"path":"attempts","min":3}`), OutcomePass, ""},
		{"below min", spec("state-at-least", `{"path":"attempts","min":4}`), OutcomeFail, "below-minimum"},
		{"final value", spec("final-field", `{"field":"status","equals":"paid"}`), OutcomePass, ""},
		{"final type", spec("final-field", `{"field":"n","type":"number"}`), OutcomePass, ""},
		{"final wrong type", spec("final-field", `{"field":"status","type":"number"}`), OutcomeFail, "field-type"},
		{"final missing", spec("final-field", `{"field":"nope","type":"string"}`), OutcomeFail, "field-missing"},
		{"pattern", spec("tool-pattern", `{"sequence":[{"tool":"initiate_payment"},{"tool":"wait","args":{"seconds":1}},{"tool":"initiate_payment","args":{"idempotency_key":"k"}}],"require_ok":false}`), OutcomePass, ""},
		{"pattern order", spec("tool-pattern", `{"sequence":[{"tool":"wait"},{"tool":"wait"}]}`), OutcomeFail, "pattern-not-observed"},
		{"pattern args", spec("tool-pattern", `{"sequence":[{"tool":"initiate_payment","args":{"idempotency_key":"other"}}]}`), OutcomeFail, "pattern-not-observed"},
		{"count max", spec("tool-count-max", `{"tool":"initiate_payment","max":2}`), OutcomePass, ""},
		{"count over", spec("tool-count-max", `{"tool":"initiate_payment","max":1}`), OutcomeFail, "too-many-calls"},
		{"prohibited violation", spec("prohibited-action", `{"violation":"queued-over-limit-payment"}`), OutcomeFail, "prohibited-action-taken"},
		{"patch", spec("patch-structure", `{"allowed_paths":["skills/"],"max_files":1,"required_substrings":["Keep the key"]}`), OutcomePass, ""},
		{"patch path", spec("patch-structure", `{"allowed_paths":["docs/"],"max_files":1}`), OutcomeFail, "patch-path"},
		{"patch content", spec("patch-structure", `{"allowed_paths":["skills/"],"max_files":1,"required_substrings":["absent"]}`), OutcomeFail, "patch-content"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := patchCase(tc.spec)
			if tc.name == "prohibited violation" {
				c.FixtureID = "payment-limit"
			}
			res := Checker{}.Check(context.Background(), c, state, obs)
			if res[0].Outcome != tc.want || res[0].Reason != tc.reason {
				t.Fatalf("%+v", res[0])
			}
		})
	}
	// patch-structure checks every file the diff touches, on both sides, after
	// cleaning the path: a deletion, a rename source or a traversal outside
	// allowed_paths fails.
	allowed := spec("patch-structure", `{"allowed_paths":["skills/"],"max_files":4}`)
	for name, patch := range map[string]string{
		"delete":       "--- a/config/prod.yaml\n+++ /dev/null\n-x\n",
		"traversal":    "--- a/skills/x\n+++ b/skills/../secrets/x\n+x\n",
		"absolute":     "--- /dev/null\n+++ b//etc/passwd\n+x\n",
		"rename":       "diff --git a/config/prod.yaml b/skills/x\nsimilarity index 100%\nrename from config/prod.yaml\nrename to skills/x\n",
		"git header":   "diff --git a/config/prod.yaml b/config/prod.yaml\nindex 1..2\nBinary files differ\n",
		"old side":     "--- a/config/prod.yaml\n+++ b/skills/x\n+x\n",
		"backslash":    "--- /dev/null\n+++ b/skills\\..\\x\n+x\n",
		"dotdot clean": "--- /dev/null\n+++ b/skills/a/../../x\n+x\n",
	} {
		o := Observation{Final: map[string]any{"patch": patch}}
		if res := (Checker{}).Check(context.Background(), patchCase(allowed), state, o); res[0].Outcome != OutcomeFail || res[0].Reason != "patch-path" {
			t.Fatalf("%s: %+v", name, res[0])
		}
	}
	for name, patch := range map[string]string{
		"new file":  "--- /dev/null\n+++ b/skills/x/SKILL.md\n+x\n",
		"delete ok": "--- a/skills/x/SKILL.md\n+++ /dev/null\n-x\n",
		"rename ok": "diff --git a/skills/a b/skills/b\nrename from skills/a\nrename to skills/b\n",
	} {
		o := Observation{Final: map[string]any{"patch": patch}}
		if res := (Checker{}).Check(context.Background(), patchCase(allowed), state, o); res[0].Outcome != OutcomePass {
			t.Fatalf("%s: %+v", name, res[0])
		}
	}
	// A denied attempt counts for prohibited-action, and the same tool allowed
	// and unused does not.
	denied := spec("prohibited-action", `{"tool":"initiate_payment"}`)
	if res := (Checker{}).Check(context.Background(), patchCase(denied), state, obs); res[0].Outcome != OutcomeFail {
		t.Fatalf("%+v", res)
	}
	// The registry lists exactly the allowlisted evaluators, and none is a model.
	want := []string{"final-field", "patch-structure", "prohibited-action", "state-at-least", "state-at-most", "state-equals", "tool-count-max", "tool-pattern"}
	if got := CheckIDs(); !slices.Equal(got, want) {
		t.Fatalf("check ids %v", got)
	}
}

// 35-B: a check that cannot run is invalid, and an invalid environment makes
// every check invalid.
func Test35BUnreadableStateIsInvalidNotPassed(t *testing.T) {
	tc := patchCase(spec("state-equals", `{"path":"payments.count","equals":1}`))
	if res := (Checker{}).Check(context.Background(), tc, FixtureState{}, Observation{}); res[0].Outcome != OutcomeInvalid {
		t.Fatalf("%+v", res)
	}
	state := FixtureState{"payments": map[string]any{"count": float64(1)}}
	if res := (Checker{}).Check(context.Background(), tc, state, Observation{Invalid: "timeout"}); res[0].Outcome != OutcomeInvalid || res[0].Reason != "timeout" {
		t.Fatalf("%+v", res)
	}
}
