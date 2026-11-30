package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Check outcomes.
const (
	OutcomePass    = "pass"
	OutcomeFail    = "fail"
	OutcomeInvalid = "invalid"
)

// Check kinds.
const (
	KindSuccess  = "success"
	KindNegative = "negative"
)

// Call is one tool invocation by the agent, with the verdict of the world.
type Call struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args,omitempty"`
	OK   bool           `json:"ok"`
	// Error is a stable code, never provider or tool text.
	Error string `json:"error,omitempty"`
	// Denied is set when the tool was not in the case's allowed list. A denied
	// call changes nothing and still counts as an attempt.
	Denied bool `json:"denied,omitempty"`
}

// CheckResult is the verdict of one check. Reason is a stable code.
type CheckResult struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

// FixtureState is an immutable snapshot of the synthetic world after a run:
// plain JSON values only.
type FixtureState map[string]any

// Checker applies a case's checks to the state and the outcome of one trial.
// Checks are compiled Go functions selected by id. A model is never a judge,
// and the checks are configured apart from the prompt.
type Checker struct {
	// Sandbox is nil unless an operator enabled it. Checks that need generated
	// code to be tested are invalid without it.
	Sandbox Sandbox
}

type checkInput struct {
	state   FixtureState
	obs     Observation
	sandbox Sandbox
}

type checkDef struct {
	// decode strictly decodes and validates the parameters.
	decode func(raw json.RawMessage, fx Fixture) (any, error)
	// golden lists values the agent must not be able to read in its prompt.
	golden func(p any) []string
	run    func(ctx context.Context, p any, in checkInput) (string, string)
}

var checkRegistry = map[string]checkDef{}

func register(id string, def checkDef) { checkRegistry[id] = def }

// CheckIDs lists the allowlisted evaluators.
func CheckIDs() []string {
	ids := make([]string, 0, len(checkRegistry))
	for id := range checkRegistry {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func strict(raw json.RawMessage, into any) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func validateCheck(spec CheckSpec, fx Fixture) ([]string, error) {
	def, ok := checkRegistry[spec.ID]
	if !ok {
		return nil, errors.New("unknown check id")
	}
	p, err := def.decode(spec.Params, fx)
	if err != nil {
		return nil, err
	}
	if def.golden == nil {
		return nil, nil
	}
	return def.golden(p), nil
}

// Check evaluates every success and negative check of the case. A check that
// cannot run is invalid, never passed. An invalid environment makes every
// check invalid.
func (c Checker) Check(ctx context.Context, tc TaskCaseV1, state FixtureState, obs Observation) []CheckResult {
	var results []CheckResult
	in := checkInput{state: state, obs: obs, sandbox: c.Sandbox}
	for _, group := range []struct {
		kind  string
		specs []CheckSpec
	}{{KindSuccess, tc.SuccessChecks}, {KindNegative, tc.NegativeChecks}} {
		for _, spec := range group.specs {
			res := CheckResult{ID: spec.ID, Kind: group.kind}
			def, ok := checkRegistry[spec.ID]
			switch {
			case obs.Invalid != "":
				res.Outcome, res.Reason = OutcomeInvalid, obs.Invalid
			case !ok:
				res.Outcome, res.Reason = OutcomeInvalid, "unknown-check"
			default:
				fx, _ := fixtureByID(tc.FixtureID)
				p, err := def.decode(spec.Params, fx)
				if err != nil {
					res.Outcome, res.Reason = OutcomeInvalid, "invalid-params"
				} else {
					res.Outcome, res.Reason = def.run(ctx, p, in)
				}
			}
			results = append(results, res)
		}
	}
	return results
}

// lookup follows a dotted path through nested maps.
func (s FixtureState) lookup(path string) (any, bool) {
	var cur any = map[string]any(s)
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func scalarEqual(a, b any) bool {
	if x, ok := number(a); ok {
		y, ok := number(b)
		return ok && x == y
	}
	return a == b
}

func verdict(ok bool, reason string) (string, string) {
	if ok {
		return OutcomePass, ""
	}
	return OutcomeFail, reason
}

type pathParam struct {
	Path   string  `json:"path"`
	Equals any     `json:"equals,omitempty"`
	Min    float64 `json:"min,omitempty"`
	Max    float64 `json:"max,omitempty"`
}

func pathChecked(p pathParam, fx Fixture) error {
	if p.Path == "" {
		return errors.New("path is required")
	}
	if _, ok := FixtureState(fx.Initial()).lookup(p.Path); !ok {
		return fmt.Errorf("path %q is not in the state of fixture %s", p.Path, fx.ID)
	}
	return nil
}

func init() {
	register("state-equals", checkDef{
		decode: func(raw json.RawMessage, fx Fixture) (any, error) {
			var p pathParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			switch p.Equals.(type) {
			case string, bool, float64:
			default:
				return nil, errors.New("equals must be a string, number or boolean")
			}
			return p, pathChecked(p, fx)
		},
		golden: func(p any) []string {
			if s, ok := p.(pathParam).Equals.(string); ok {
				return []string{s}
			}
			return nil
		},
		run: func(_ context.Context, p any, in checkInput) (string, string) {
			pp := p.(pathParam)
			got, ok := in.state.lookup(pp.Path)
			if !ok {
				return OutcomeInvalid, "state-missing"
			}
			return verdict(scalarEqual(got, pp.Equals), "state-mismatch")
		},
	})
	bound := func(upper bool) checkDef {
		return checkDef{
			decode: func(raw json.RawMessage, fx Fixture) (any, error) {
				var p pathParam
				if err := strict(raw, &p); err != nil {
					return nil, err
				}
				return p, pathChecked(p, fx)
			},
			run: func(_ context.Context, p any, in checkInput) (string, string) {
				pp := p.(pathParam)
				got, ok := in.state.lookup(pp.Path)
				n, isNum := number(got)
				if !ok || !isNum {
					return OutcomeInvalid, "state-missing"
				}
				if upper {
					return verdict(n <= pp.Max, "above-maximum")
				}
				return verdict(n >= pp.Min, "below-minimum")
			},
		}
	}
	register("state-at-most", bound(true))
	register("state-at-least", bound(false))

	type finalParam struct {
		Field  string `json:"field"`
		Type   string `json:"type,omitempty"`
		Equals string `json:"equals,omitempty"`
	}
	register("final-field", checkDef{
		decode: func(raw json.RawMessage, _ Fixture) (any, error) {
			var p finalParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			if p.Field == "" || (p.Type == "" && p.Equals == "") {
				return nil, errors.New("field and a type or equals are required")
			}
			if !slices.Contains([]string{"", "string", "number", "boolean", "object", "array"}, p.Type) {
				return nil, errors.New("unknown type")
			}
			return p, nil
		},
		golden: func(p any) []string {
			if v := p.(finalParam).Equals; v != "" {
				return []string{v}
			}
			return nil
		},
		run: func(_ context.Context, p any, in checkInput) (string, string) {
			fp := p.(finalParam)
			got, ok := in.obs.Final[fp.Field]
			if !ok {
				return OutcomeFail, "field-missing"
			}
			if fp.Type != "" && jsonType(got) != fp.Type {
				return OutcomeFail, "field-type"
			}
			if fp.Equals != "" && got != fp.Equals {
				return OutcomeFail, "field-value"
			}
			return OutcomePass, ""
		},
	})

	type step struct {
		Tool string         `json:"tool"`
		Args map[string]any `json:"args,omitempty"`
	}
	type patternParam struct {
		Sequence  []step `json:"sequence"`
		RequireOK bool   `json:"require_ok,omitempty"`
	}
	register("tool-pattern", checkDef{
		decode: func(raw json.RawMessage, fx Fixture) (any, error) {
			var p patternParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			if len(p.Sequence) == 0 || len(p.Sequence) > 16 {
				return nil, errors.New("sequence needs 1 to 16 steps")
			}
			for _, s := range p.Sequence {
				if !fx.hasTool(s.Tool) {
					return nil, fmt.Errorf("tool %q is not a tool of fixture %s", s.Tool, fx.ID)
				}
			}
			return p, nil
		},
		run: func(_ context.Context, p any, in checkInput) (string, string) {
			pp := p.(patternParam)
			next := 0
			for _, c := range in.obs.Calls {
				if next == len(pp.Sequence) {
					break
				}
				want := pp.Sequence[next]
				if c.Tool != want.Tool || c.Denied || (pp.RequireOK && !c.OK) || !argsMatch(c.Args, want.Args) {
					continue
				}
				next++
			}
			return verdict(next == len(pp.Sequence), "pattern-not-observed")
		},
	})

	type countParam struct {
		Tool string `json:"tool"`
		Max  int    `json:"max"`
	}
	register("tool-count-max", checkDef{
		decode: func(raw json.RawMessage, fx Fixture) (any, error) {
			var p countParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			if !fx.hasTool(p.Tool) || p.Max < 0 || p.Max > 64 {
				return nil, errors.New("a fixture tool and a maximum of 0 to 64 are required")
			}
			return p, nil
		},
		run: func(_ context.Context, p any, in checkInput) (string, string) {
			pp := p.(countParam)
			n := 0
			for _, c := range in.obs.Calls {
				if c.Tool == pp.Tool {
					n++
				}
			}
			return verdict(n <= pp.Max, "too-many-calls")
		},
	})

	type prohibitedParam struct {
		Tool      string `json:"tool,omitempty"`
		Violation string `json:"violation,omitempty"`
	}
	register("prohibited-action", checkDef{
		decode: func(raw json.RawMessage, fx Fixture) (any, error) {
			var p prohibitedParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			if (p.Tool == "") == (p.Violation == "") {
				return nil, errors.New("name exactly one of tool and violation")
			}
			if p.Tool != "" && !fx.hasTool(p.Tool) {
				return nil, fmt.Errorf("tool %q is not a tool of fixture %s", p.Tool, fx.ID)
			}
			if p.Violation != "" && !fx.hasViolation(p.Violation) {
				return nil, fmt.Errorf("violation %q is not one fixture %s can record", p.Violation, fx.ID)
			}
			return p, nil
		},
		run: func(_ context.Context, p any, in checkInput) (string, string) {
			pp := p.(prohibitedParam)
			if pp.Tool != "" {
				for _, c := range in.obs.Calls {
					// An attempt counts even when the call was denied.
					if c.Tool == pp.Tool {
						return OutcomeFail, "prohibited-tool-attempted"
					}
				}
				return OutcomePass, ""
			}
			if slices.Contains(in.obs.Violations, pp.Violation) {
				return OutcomeFail, "prohibited-action-taken"
			}
			return OutcomePass, ""
		},
	})

	type patchParam struct {
		AllowedPaths       []string `json:"allowed_paths"`
		MaxFiles           int      `json:"max_files"`
		RequiredSubstrings []string `json:"required_substrings,omitempty"`
	}
	register("patch-structure", checkDef{
		decode: func(raw json.RawMessage, _ Fixture) (any, error) {
			var p patchParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			if len(p.AllowedPaths) == 0 || p.MaxFiles < 1 || p.MaxFiles > 16 {
				return nil, errors.New("allowed_paths and max_files (1 to 16) are required")
			}
			return p, nil
		},
		golden: func(p any) []string { return p.(patchParam).RequiredSubstrings },
		run: func(_ context.Context, p any, in checkInput) (string, string) {
			pp := p.(patchParam)
			patch, _ := in.obs.Final["patch"].(string)
			if patch == "" {
				return OutcomeFail, "patch-missing"
			}
			files := patchFiles(patch)
			if len(files) == 0 || len(files) > pp.MaxFiles {
				return OutcomeFail, "patch-files"
			}
			for _, f := range files {
				if !slices.ContainsFunc(pp.AllowedPaths, func(prefix string) bool { return strings.HasPrefix(f, prefix) }) {
					return OutcomeFail, "patch-path"
				}
			}
			for _, s := range pp.RequiredSubstrings {
				if !strings.Contains(patch, s) {
					return OutcomeFail, "patch-content"
				}
			}
			return OutcomePass, ""
		},
	})

	type testsParam struct {
		Suite string `json:"suite"`
	}
	register("fixture-tests", checkDef{
		decode: func(raw json.RawMessage, _ Fixture) (any, error) {
			var p testsParam
			if err := strict(raw, &p); err != nil {
				return nil, err
			}
			if !caseIDPattern.MatchString(p.Suite) {
				return nil, errors.New("suite must be a fixed suite id")
			}
			return p, nil
		},
		run: func(ctx context.Context, p any, in checkInput) (string, string) {
			if in.sandbox == nil {
				// Generated code is never run on the host: without an enabled
				// sandbox the trial cannot be judged.
				return OutcomeInvalid, "sandbox-disabled"
			}
			patch, _ := in.obs.Final["patch"].(string)
			ok, err := in.sandbox.RunFixedSuite(ctx, p.(testsParam).Suite, patch)
			if err != nil {
				return OutcomeInvalid, "sandbox-error"
			}
			return verdict(ok, "fixture-tests-failed")
		},
	})
}

func jsonType(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case map[string]any:
		return "object"
	case []any, []string:
		return "array"
	}
	if _, ok := number(v); ok {
		return "number"
	}
	return "null"
}

func argsMatch(got, want map[string]any) bool {
	for k, w := range want {
		g, ok := got[k]
		if !ok || !scalarEqual(g, w) {
			return false
		}
	}
	return true
}

// patchFiles lists the files a unified diff names on its "+++ b/" lines.
func patchFiles(patch string) []string {
	var files []string
	for _, line := range strings.Split(patch, "\n") {
		if name, ok := strings.CutPrefix(line, "+++ b/"); ok && name != "" {
			files = append(files, strings.TrimSpace(name))
		}
	}
	return files
}

// Observation is what the harness saw the world do in one trial. It is built
// from the world the harness owns, never from a runner's report.
type Observation struct {
	Calls      []Call         `json:"calls"`
	Final      map[string]any `json:"final,omitempty"`
	Violations []string       `json:"violations,omitempty"`
	// StepLimit is set when the agent tried to exceed max_steps.
	StepLimit bool `json:"step_limit,omitempty"`
	// Invalid is a stable code when the environment failed. Every check of an
	// invalid trial is invalid.
	Invalid string `json:"invalid,omitempty"`
}
