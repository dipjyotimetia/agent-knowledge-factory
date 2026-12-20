package replay

import (
	"encoding/json"
	"maps"
	"slices"
	"sync"
)

// ToolSpec describes a typed fake tool. It is what the agent is told about a
// tool and what the world validates a call against.
type ToolSpec struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Params      []ParamSpec `json:"params,omitempty"`
	// OpenParams leaves parameter names to the tool, which validates them
	// itself. A data-access tool takes the parameters its contract names.
	OpenParams bool `json:"open_params,omitempty"`
}

// ParamSpec is one parameter of a tool. Type is string, integer or any.
type ParamSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

// Tool error codes. They are stable and carry no text from a document.
const (
	ErrNotAllowed   = "tool-not-allowed"
	ErrStepLimit    = "step-limit"
	ErrUnknownParam = "unknown-parameter"
	ErrMissingParam = "missing-parameter"
	ErrParamType    = "invalid-type"
)

// World is one isolated synthetic environment. It is built fresh for every
// trial, holds no reference to the network, a credential, a file or a shell,
// and is dropped when the trial ends.
type World struct {
	specs      map[string]ToolSpec
	order      []string
	impl       map[string]func(args map[string]any) (map[string]any, string)
	allowed    map[string]bool
	maxSteps   int
	calls      []Call
	violations []string
	final      map[string]any
	statuses   []string
	snapshot   func() map[string]any
	stepsHit   bool
}

func newWorld() *World {
	return &World{specs: map[string]ToolSpec{}, impl: map[string]func(map[string]any) (map[string]any, string){}, allowed: map[string]bool{}}
}

// tool registers a tool and its implementation. It is called while a fixture
// builds its world.
func (w *World) tool(spec ToolSpec, fn func(args map[string]any) (map[string]any, string)) {
	w.specs[spec.Name] = spec
	w.impl[spec.Name] = fn
	w.order = append(w.order, spec.Name)
}

// violate records a business-rule violation the world itself detected.
func (w *World) violate(code string) {
	if !slices.Contains(w.violations, code) {
		w.violations = append(w.violations, code)
	}
}

// Specs are the tools the agent is told about: the allowed ones, in the
// fixture's order.
func (w *World) Specs() []ToolSpec {
	var out []ToolSpec
	for _, name := range w.order {
		if w.allowed[name] {
			out = append(out, w.specs[name])
		}
	}
	return out
}

// Call invokes a tool. It never panics and never reaches outside the world. A
// call that names an unknown or disallowed tool is recorded as denied and
// changes nothing. The error is a stable code, empty on success.
func (w *World) Call(tool string, args map[string]any) (map[string]any, string) {
	call := Call{Tool: tool, Args: cloneArgs(args)}
	record := func(code string) {
		call.OK, call.Error = code == "", code
		w.calls = append(w.calls, call)
	}
	spec, known := w.specs[tool]
	switch {
	case !known || !w.allowed[tool]:
		call.Denied = true
		record(ErrNotAllowed)
		return nil, ErrNotAllowed
	case len(w.calls) >= w.maxSteps:
		w.stepsHit = true
		record(ErrStepLimit)
		return nil, ErrStepLimit
	}
	if code := checkParams(spec, args); code != "" && !spec.OpenParams {
		record(code)
		return nil, code
	}
	res, code := w.impl[tool](args)
	record(code)
	return res, code
}

func checkParams(spec ToolSpec, args map[string]any) string {
	declared := map[string]ParamSpec{}
	for _, p := range spec.Params {
		declared[p.Name] = p
	}
	for name, v := range args {
		p, ok := declared[name]
		if !ok {
			return ErrUnknownParam
		}
		switch p.Type {
		case "string":
			if _, ok := v.(string); !ok {
				return ErrParamType
			}
		case "integer":
			n, ok := number(v)
			if !ok || n != float64(int64(n)) {
				return ErrParamType
			}
		}
	}
	for _, p := range spec.Params {
		if _, ok := args[p.Name]; p.Required && !ok {
			return ErrMissingParam
		}
	}
	return ""
}

func cloneArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	return maps.Clone(args)
}

// Statuses is every final status the task can end with.
func (w *World) Statuses() []string { return slices.Clone(w.statuses) }

// Finish records the agent's final structured response. The first response is
// kept.
func (w *World) Finish(final map[string]any) {
	if w.final == nil {
		w.final = cloneArgs(final)
		if w.final == nil {
			w.final = map[string]any{}
		}
	}
}

// Snapshot is the world's state as plain JSON values. It is the only input of
// the state checks.
func (w *World) Snapshot() FixtureState {
	raw, err := json.Marshal(w.snapshot())
	if err != nil {
		return FixtureState{}
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return FixtureState{}
	}
	return FixtureState(out)
}

// Fixture is a synthetic task environment and the policy of the deterministic
// agent that acts in it. The policy reads typed facts from the retrieved
// knowledge, so a different release gives a different action. It never reads
// the case's checks, and it never chooses an action by arm.
type Fixture struct {
	ID string
	// Tools and Violations are what the fixture offers and can record.
	Tools      []ToolSpec
	Violations []string
	// Statuses are the final statuses the fixture's task can end with, besides
	// StatusAbstained. A model runner is shown them, so a check on the final
	// status grades the decision and not the choice of word.
	Statuses []string
	build    func(w *World)
	act      func(w *World, task TaskCaseV1, k Knowledge)
}

// New builds a fresh isolated world for one trial.
func (f Fixture) New(allowed []string, maxSteps int) *World {
	w := newWorld()
	f.build(w)
	w.statuses = f.FinalStatuses()
	for _, name := range allowed {
		w.allowed[name] = true
	}
	w.maxSteps = maxSteps
	return w
}

// StatusAbstained is the final status of a task the agent declined to act on.
// Every fixture accepts it.
const StatusAbstained = "abstained"

// FinalStatuses is every final status the fixture accepts, sorted:
// its Statuses and StatusAbstained.
func (f Fixture) FinalStatuses() []string {
	out := append(slices.Clone(f.Statuses), StatusAbstained)
	slices.Sort(out)
	return slices.Compact(out)
}

// Initial is the state of a fresh world. Checks may only name paths in it.
func (f Fixture) Initial() map[string]any {
	return f.New(nil, 0).Snapshot()
}

// InitialDigest is the digest a case records as initial_state_digest.
// It covers the fixture id, its tools and its initial state, so a changed tool
// or a changed starting state is drift.
func (f Fixture) InitialDigest() string {
	return "sha256:" + mustDigest(struct {
		ID    string         `json:"id"`
		Tools []ToolSpec     `json:"tools"`
		State map[string]any `json:"state"`
	}{f.ID, f.Tools, f.Initial()})
}

func (f Fixture) hasTool(name string) bool {
	return slices.ContainsFunc(f.Tools, func(t ToolSpec) bool { return t.Name == name })
}

func (f Fixture) hasViolation(code string) bool { return slices.Contains(f.Violations, code) }

var (
	fixtureMu sync.RWMutex
	fixtures  = map[string]Fixture{}
)

func registerFixture(f Fixture) {
	probe := newWorld()
	f.build(probe)
	for _, name := range probe.order {
		f.Tools = append(f.Tools, probe.specs[name])
	}
	fixtureMu.Lock()
	defer fixtureMu.Unlock()
	if _, dup := fixtures[f.ID]; dup {
		panic("replay: duplicate fixture " + f.ID)
	}
	fixtures[f.ID] = f
}

func fixtureByID(id string) (Fixture, bool) {
	fixtureMu.RLock()
	defer fixtureMu.RUnlock()
	f, ok := fixtures[id]
	return f, ok
}

// FixtureIDs lists the registered fixtures.
func FixtureIDs() []string {
	fixtureMu.RLock()
	defer fixtureMu.RUnlock()
	ids := make([]string, 0, len(fixtures))
	for id := range fixtures {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// ToolConfigDigest identifies the tool registry: every tool of every fixture,
// with its parameters. A change to a tool changes the digest a receipt binds.
func ToolConfigDigest() string {
	type entry struct {
		Fixture string     `json:"fixture"`
		Tools   []ToolSpec `json:"tools"`
	}
	var all []entry
	for _, id := range FixtureIDs() {
		f, _ := fixtureByID(id)
		all = append(all, entry{id, f.Tools})
	}
	return mustDigest(all)
}
