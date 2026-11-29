package procedure

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
)

var proofPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// PatternVersion identifies the pattern digest and the reduction rules. A
// change needs a new version so old and new candidates never share a signature.
const PatternVersion = 1

type call struct {
	tool    Tool
	outcome experience.Outcome
	span    string
	parent  string
}

// Reduce turns one run into an Observation. It is pure: it reads only the run
// and the policy, performs no I/O and returns the same result for the same
// input. It decides three things and nothing else:
//
//   - whether the run carries an independent objective proof (a client-supplied
//     check reference with a check result, not the agent's own claim),
//   - whether the run's tool calls form a pattern made only of allowed tools,
//     with retries that did not contribute removed, and
//   - how the run counts: as a success, as a counterexample to the same pattern
//     (the independent check failed, or a person durably corrected it), or not
//     at all.
//
// Arguments, results and text are never read.
func Reduce(p Policy, run learning.Run) Observation {
	s := run.Summary
	obs := Observation{RunID: s.RunID, ActorID: s.ActorID, AgentVersion: s.AgentVersion, ReleaseID: learning.SafeRelease(s.ActiveRevision),
		Scope: ScopeWorkspace, OutcomeProofID: s.CheckRef}
	var calls []call
	var completed *experience.StoredEvent
	durableCorrection := false
	for i := range run.Events {
		ev := &run.Events[i]
		switch ev.Type {
		case experience.TypeToolCompleted:
			obs.HadTools = true
			tool, class := p.Resolve(ev.ToolName)
			switch class {
			case ToolPrivileged:
				obs.Excluded = ExcludedPrivileged
			case ToolUnknown:
				if obs.Excluded == "" {
					obs.Excluded = ExcludedUnknownTool
				}
			}
			calls = append(calls, call{tool: tool, outcome: ev.Outcome, span: ev.SpanID, parent: ev.ParentSpanID})
		case experience.TypeHumanCorrected:
			if run.Corrections == nil || run.Corrections[ev.ID] != learning.ClassLocal {
				durableCorrection = true
			}
		case experience.TypeRunCompleted:
			if completed == nil {
				completed = ev
			}
		}
	}
	if completed != nil {
		obs.EventID, obs.ObservedAt = completed.ID, completed.OccurredAt.UTC()
	}
	if s.DurationMS != nil {
		obs.Duration = time.Duration(*s.DurationMS) * time.Millisecond
	}
	exclude := func(reason Exclusion) Observation {
		if obs.Excluded == "" || reason == ExcludedPrivileged {
			obs.Excluded = reason
		}
		obs.Role = RoleNone
		return obs
	}
	if obs.Excluded == ExcludedPrivileged {
		return obs
	}
	switch {
	case s.Status != "completed" || completed == nil:
		return exclude(ExcludedIncomplete)
	case s.CompletionConflict || s.StartConflict:
		return exclude(ExcludedConflict)
	case s.Outcome == experience.OutcomeCancelled:
		return exclude(ExcludedCancelled)
	case s.Outcome != experience.OutcomeSuccess && s.Outcome != experience.OutcomeFailure:
		return exclude(ExcludedOutcome)
	case s.OutcomeSource != experience.SourceIndependentCheck:
		// The agent's own report is not proof. Neither success nor failure of
		// that kind counts.
		return exclude(ExcludedSelfReported)
	case !proofPattern.MatchString(s.CheckRef):
		return exclude(ExcludedNoProof)
	case s.Outcome == experience.OutcomeSuccess && s.ReportedOutcome == experience.OutcomeFailure:
		// The check passed while the agent reported failure. The proof and the
		// run disagree, so the run is not a clean success.
		return exclude(ExcludedInconsistent)
	}
	obs.TaskKind = learning.SafeTask(s.TaskKind)
	if obs.TaskKind == "unknown" {
		return exclude(ExcludedNoTask)
	}
	if obs.Excluded != "" {
		return obs
	}
	steps, reason := shape(calls)
	if reason != "" {
		if s.Outcome == experience.OutcomeFailure && (reason == ExcludedToolFailure) {
			reason = ExcludedOtherPattern
		}
		return exclude(reason)
	}
	for _, uri := range learning.Analyse(run).Entities {
		if learning.SafeEntity(uri) != learning.EntityNone {
			obs.Entities = append(obs.Entities, uri)
		}
	}
	obs.Steps = steps
	obs.Pattern = patternDigest(obs.TaskKind, obs.Scope, obs.Entities, steps)
	obs.Signature = learning.Signature(learning.KindProcedureOpportunity, obs.TaskKind, learning.ReasonProcedureProven, Entity(obs.Pattern), obs.ReleaseID)
	switch {
	case durableCorrection:
		obs.Role, obs.CounterKind = RoleCounterexample, CounterHumanCorrect
		if s.Outcome == experience.OutcomeFailure {
			obs.CounterKind = CounterCheckFailed
		}
	case s.Outcome == experience.OutcomeFailure:
		obs.Role, obs.CounterKind = RoleCounterexample, CounterCheckFailed
	default:
		obs.Role = RoleSuccess
	}
	return obs
}

// Entity is the candidate entity of a pattern. The scanner stores it in the
// shared learning_candidates.entity column.
func Entity(pattern string) string { return "procedure:" + pattern[:40] }

// shape builds the canonical steps of a run. A failed call that a later call of
// the same tool replaced is a retry that contributed nothing and is dropped. A
// failure nothing replaced, or an outcome that is not success or failure,
// excludes the run. Steps without an explicit parent span depend on the step
// before them, so the observed order is kept. A step whose parent span is
// another step depends only on that step, and steps that share such a parent
// have no order between them, so they are put in a canonical order. Nothing is
// inferred from timing or from text.
func shape(calls []call) ([]ActionShape, Exclusion) {
	var kept []call
	for i, c := range calls {
		switch c.outcome {
		case experience.OutcomeSuccess:
			kept = append(kept, c)
		case experience.OutcomeFailure:
			replaced := false
			for _, later := range calls[i+1:] {
				if later.tool.Name == c.tool.Name && later.outcome == experience.OutcomeSuccess {
					replaced = true
					break
				}
			}
			if !replaced {
				return nil, ExcludedToolFailure
			}
		default:
			return nil, ExcludedToolOutcome
		}
	}
	switch {
	case len(kept) == 0:
		return nil, ExcludedIncomplete
	case len(kept) > MaxSteps:
		return nil, ExcludedTooManySteps
	}
	spans := map[string]int{}
	after := make([][]int, len(kept))
	for k, c := range kept {
		if c.parent != "" {
			if at, ok := spans[c.parent]; ok {
				after[k] = []int{at}
			}
		}
		if after[k] == nil && k > 0 {
			after[k] = []int{k - 1}
		}
		if c.span != "" {
			if _, dup := spans[c.span]; !dup {
				spans[c.span] = k
			}
		}
	}
	order := canonicalOrder(kept, after)
	pos := make([]int, len(kept))
	for newIdx, old := range order {
		pos[old] = newIdx
	}
	out := make([]ActionShape, len(kept))
	for newIdx, old := range order {
		c := kept[old]
		deps := make([]int, 0, len(after[old]))
		for _, a := range after[old] {
			deps = append(deps, pos[a])
		}
		sort.Ints(deps)
		out[newIdx] = ActionShape{Index: newIdx, Tool: c.tool.Name, Purpose: c.tool.Purpose, ParamSchema: c.tool.ParamSchema, After: deps, Result: ResultOK}
	}
	return out, ""
}

func actionKey(c call) string { return c.tool.Name + "|" + c.tool.Purpose + "|" + c.tool.ParamSchema }

// canonicalOrder is a topological order in which steps that are ready together
// are sorted by action key and then by observed position.
func canonicalOrder(kept []call, after [][]int) []int {
	n := len(kept)
	remaining := make([]int, n)
	children := make([][]int, n)
	for k := range kept {
		remaining[k] = len(after[k])
		for _, a := range after[k] {
			children[a] = append(children[a], k)
		}
	}
	var ready []int
	for k := range kept {
		if remaining[k] == 0 {
			ready = append(ready, k)
		}
	}
	var order []int
	for len(ready) > 0 {
		sort.SliceStable(ready, func(i, j int) bool {
			ki, kj := actionKey(kept[ready[i]]), actionKey(kept[ready[j]])
			if ki != kj {
				return ki < kj
			}
			return ready[i] < ready[j]
		})
		next := ready[0]
		ready = ready[1:]
		order = append(order, next)
		for _, c := range children[next] {
			remaining[c]--
			if remaining[c] == 0 {
				ready = append(ready, c)
			}
		}
	}
	return order
}

// patternDigest is the SHA-256 of the canonical pattern. It excludes timing,
// actors, run identifiers and every value an event could carry freely.
func patternDigest(task, scope string, entities []string, steps []ActionShape) string {
	type step struct {
		Tool    string `json:"tool"`
		Purpose string `json:"purpose"`
		Schema  string `json:"schema"`
		After   []int  `json:"after"`
		Result  string `json:"result"`
	}
	canon := struct {
		V        int      `json:"v"`
		Task     string   `json:"task"`
		Scope    string   `json:"scope"`
		Entities []string `json:"entities"`
		Steps    []step   `json:"steps"`
	}{V: PatternVersion, Task: task, Scope: scope, Entities: append([]string{}, entities...)}
	for _, st := range steps {
		canon.Steps = append(canon.Steps, step{Tool: st.Tool, Purpose: st.Purpose, Schema: st.ParamSchema, After: append([]int{}, st.After...), Result: st.Result})
	}
	raw, _ := json.Marshal(canon)
	sum := sha256.Sum256(append([]byte("akf-procedure/v1\n"), raw...))
	return hex.EncodeToString(sum[:])
}
