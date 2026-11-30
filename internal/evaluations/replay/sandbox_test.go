package replay

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func goodSandbox() SandboxSpec {
	return SandboxSpec{Enabled: true, NonRoot: true, ReadOnlyBase: true, WritableTemp: true, NoNetwork: true, NoHostMounts: true, NoCredentials: true,
		TimeoutMS: 5000, MaxMemoryMB: 256, MaxProcesses: 8, Suites: map[string][]string{"patch-suite": {"/opt/fixture/run-tests", "--suite", "patch"}}}
}

// 35-D: the sandbox is off by default, and a policy that relaxes any isolation
// property, names a shell or lacks a limit is refused.
func Test35DSandboxPolicyRefusesAnythingUnsafe(t *testing.T) {
	if err := (SandboxSpec{}).Validate(); err != nil {
		t.Fatalf("a disabled sandbox must be valid: %v", err)
	}
	if sb, err := NewSandbox(SandboxSpec{}); sb != nil || err != nil {
		t.Fatalf("disabled sandbox: %v %v", sb, err)
	}
	if err := goodSandbox().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*SandboxSpec){
		"root":           func(s *SandboxSpec) { s.NonRoot = false },
		"writable base":  func(s *SandboxSpec) { s.ReadOnlyBase = false },
		"no temp":        func(s *SandboxSpec) { s.WritableTemp = false },
		"network":        func(s *SandboxSpec) { s.NoNetwork = false },
		"host mounts":    func(s *SandboxSpec) { s.NoHostMounts = false },
		"credentials":    func(s *SandboxSpec) { s.NoCredentials = false },
		"no timeout":     func(s *SandboxSpec) { s.TimeoutMS = 0 },
		"long timeout":   func(s *SandboxSpec) { s.TimeoutMS = 10_000_000 },
		"no memory cap":  func(s *SandboxSpec) { s.MaxMemoryMB = 0 },
		"no process cap": func(s *SandboxSpec) { s.MaxProcesses = 0 },
		"no suite":       func(s *SandboxSpec) { s.Suites = nil },
		"relative exe":   func(s *SandboxSpec) { s.Suites = map[string][]string{"patch-suite": {"run-tests"}} },
		"shell":          func(s *SandboxSpec) { s.Suites = map[string][]string{"patch-suite": {"/bin/sh", "-c", "go test"}} },
		"env":            func(s *SandboxSpec) { s.Suites = map[string][]string{"patch-suite": {"/usr/bin/env", "go"}} },
		"shell argument": func(s *SandboxSpec) { s.Suites = map[string][]string{"patch-suite": {"/opt/x", "a; rm -rf /"}} },
		"bad suite id":   func(s *SandboxSpec) { s.Suites = map[string][]string{"../etc": {"/opt/x"}} },
	} {
		spec := goodSandbox()
		edit(&spec)
		if err := spec.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A valid, enabled policy is still refused here: no executor ships in this build.
	if sb, err := NewSandbox(goodSandbox()); sb != nil || !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("an enabled sandbox without an executor: %v %v", sb, err)
	}
}

type fakeSandbox struct {
	pass  bool
	calls []string
}

func (f *fakeSandbox) RunFixedSuite(_ context.Context, suite, patch string) (bool, error) {
	f.calls = append(f.calls, suite+":"+patch)
	return f.pass, nil
}

func patchCase(checks ...CheckSpec) TaskCaseV1 {
	return TaskCaseV1{FixtureID: "payment-retry", SuccessChecks: checks}
}

func spec(id, params string) CheckSpec { return CheckSpec{ID: id, Params: []byte(params)} }

// 35-D: a case that needs the fixture's own tests is invalid without a sandbox,
// never passed, and the generated patch is never run on the host. With a
// sandbox it runs only the fixed suite id.
func Test35DFixtureTestsAreInvalidWithoutASandbox(t *testing.T) {
	tc := patchCase(spec("fixture-tests", `{"suite":"patch-suite"}`))
	obs := Observation{Final: map[string]any{"patch": "--- a/x\n+++ b/skills/x/SKILL.md\n+change\n"}}
	res := Checker{}.Check(context.Background(), tc, FixtureState{}, obs)
	if res[0].Outcome != OutcomeInvalid || res[0].Reason != "sandbox-disabled" {
		t.Fatalf("%+v", res)
	}
	box := &fakeSandbox{pass: true}
	res = Checker{Sandbox: box}.Check(context.Background(), tc, FixtureState{}, obs)
	if res[0].Outcome != OutcomePass || len(box.calls) != 1 || box.calls[0][:12] != "patch-suite:" {
		t.Fatalf("%+v %v", res, box.calls)
	}
	box.pass = false
	if res = (Checker{Sandbox: box}).Check(context.Background(), tc, FixtureState{}, obs); res[0].Outcome != OutcomeFail {
		t.Fatalf("%+v", res)
	}
}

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
	obs := Observation{Calls: calls, Final: map[string]any{"status": "paid", "n": float64(2), "patch": "--- a/s\n+++ b/skills/payment/SKILL.md\n+Keep the key\n"}, Violations: []string{"queued-over-limit-payment"}}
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
	// A denied attempt counts for prohibited-action, and the same tool allowed
	// and unused does not.
	denied := spec("prohibited-action", `{"tool":"initiate_payment"}`)
	if res := (Checker{}).Check(context.Background(), patchCase(denied), state, obs); res[0].Outcome != OutcomeFail {
		t.Fatalf("%+v", res)
	}
	// The registry lists exactly the allowlisted evaluators, and none is a model.
	want := []string{"final-field", "fixture-tests", "patch-structure", "prohibited-action", "state-at-least", "state-at-most", "state-equals", "tool-count-max", "tool-pattern"}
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
