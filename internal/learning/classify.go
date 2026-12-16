package learning

import (
	"regexp"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
)

// CodeClass is the trusted classification of an error code. The mapping lives
// in this file, not in agent input: an agent supplies a code, never a class.
type CodeClass int

// Error code classes.
const (
	// CodeUnknown is any code this policy does not recognise. Unknown failures
	// are non-actionable and carry no claim of root cause.
	CodeUnknown CodeClass = iota
	// CodeInfra covers timeouts, network, authentication, rate limiting and
	// environment outages. It is never evidence about knowledge.
	CodeInfra
	// CodeRetrievalEmpty reports that a retrieval returned nothing.
	CodeRetrievalEmpty
	// CodeKnowledge reports that guidance was stale or wrong.
	CodeKnowledge
)

var tokenSplit = regexp.MustCompile(`[^a-z0-9]+`)

var infraTokens = toSet("timeout", "timeouts", "timedout", "deadline", "network", "dns", "connection", "connect", "econnreset",
	"econnrefused", "refused", "unreachable", "unauthorized", "unauthenticated", "forbidden", "auth", "authn", "authz",
	"authentication", "authorization", "credential", "credentials", "throttle", "throttled", "throttling", "ratelimit",
	"ratelimited", "rate", "quota", "outage", "unavailable", "env", "environment", "tls", "ssl", "oom", "sandbox",
	"401", "403", "408", "429", "500", "502", "503", "504")

var staleTokens = toSet("stale", "outdated", "obsolete", "deprecated", "superseded")

var wrongTokens = toSet("wrong", "incorrect", "bad", "invalid", "mismatch")

var guidanceTokens = toSet("guidance", "procedure", "instruction", "instructions", "policy", "runbook", "knowledge",
	"doc", "docs", "documentation", "reference", "ref")

func toSet(values ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		out[v] = struct{}{}
	}
	return out
}

func tokens(code string) []string {
	raw := tokenSplit.Split(strings.ToLower(code), -1)
	out := raw[:0]
	for _, t := range raw {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func hasAny(set map[string]struct{}, toks []string) bool {
	for _, t := range toks {
		if _, ok := set[t]; ok {
			return true
		}
	}
	return false
}

func hasAll(toks []string, want ...string) bool {
	for _, w := range want {
		found := slices.Contains(toks, w)
		if !found {
			return false
		}
	}
	return true
}

// ClassifyErrorCode maps a sanitised error code to a class. An infrastructure
// token wins over any knowledge token, so a code such as "stale_cache_timeout"
// is infrastructure. Matching is on whole tokens, never substrings.
func ClassifyErrorCode(code string) CodeClass {
	toks := tokens(code)
	switch {
	case len(toks) == 0:
		return CodeUnknown
	case hasAny(infraTokens, toks):
		return CodeInfra
	case hasAll(toks, "no", "results") || hasAll(toks, "no", "result") || hasAll(toks, "empty", "results") ||
		hasAll(toks, "empty", "result") || hasAll(toks, "zero", "results") || hasAll(toks, "no", "match") ||
		hasAll(toks, "no", "matches") || hasAll(toks, "retrieval", "empty") || hasAll(toks, "retrieval", "miss") ||
		hasAll(toks, "knowledge", "miss"):
		return CodeRetrievalEmpty
	case hasAny(staleTokens, toks) || (hasAny(wrongTokens, toks) && hasAny(guidanceTokens, toks)):
		return CodeKnowledge
	}
	return CodeUnknown
}

// MaxEntitiesPerRun bounds how many knowledge entities one run can evidence.
const MaxEntitiesPerRun = 3

// Run is the detector input: one run summary and its events in canonical
// order. Correction text is removed by NewRun, so no detector can read it.
type Run struct {
	Summary experience.Summary
	Events  []experience.StoredEvent
	// Corrections maps a human.corrected event ID to the class its feedback was
	// given (feedback classification). Nil means classification is not configured and every
	// correction counts as before. An event with no entry has no stored text
	// and cannot be inspected, so it also counts as before.
	Corrections map[string]CorrectionClass
	// Feedback holds the classified feedback of a feedback pseudo-run. It is
	// empty for an experience run.
	Feedback []FeedbackFact
}

// NewRun copies events, removes untrusted correction text and sorts into the
// canonical order used by the run reducer.
func NewRun(sum experience.Summary, events []experience.StoredEvent) Run {
	copied := make([]experience.StoredEvent, len(events))
	copy(copied, events)
	for i := range copied {
		copied[i].CorrectionText = ""
	}
	experience.Order(copied)
	return Run{Summary: sum, Events: copied}
}

// Analysis is the classification of one run. It is derived only from typed
// fields.
type Analysis struct {
	// Terminal is true when the run has a completion and no conflict. Only a
	// terminal run can be a failed run.
	Terminal bool
	Failed   bool
	// Conflicted marks a run whose completion or start events disagree.
	Conflicted bool
	// HasInfra is true when any event carries an infrastructure error code.
	HasInfra bool
	// UnknownErrors counts error codes that are not classified.
	UnknownErrors int

	RetrievalEmpty *experience.StoredEvent
	Stale          *experience.StoredEvent
	CheckFailed    *experience.StoredEvent
	Corrections    []experience.StoredEvent
	// Flags are the human.flagged events of the run, in canonical order.
	Flags []experience.StoredEvent

	// Entities are the cited knowledge URIs, used refs first, sorted, bounded.
	Entities []string
	// Releases maps an entity to the release it was last cited at.
	Releases map[string]string
}

// Analyse classifies a run.
func Analyse(run Run) Analysis {
	s := run.Summary
	a := Analysis{
		Conflicted: s.CompletionConflict || s.StartConflict,
		Releases:   map[string]string{},
	}
	a.Terminal = s.Status == "completed" && !a.Conflicted
	a.Failed = a.Terminal && s.Outcome == experience.OutcomeFailure
	used, retrieved := map[string]struct{}{}, map[string]struct{}{}
	for i := range run.Events {
		ev := &run.Events[i]
		switch ev.Type {
		case experience.TypeKnowledgeRetrieved, experience.TypeKnowledgeUsed:
			set := retrieved
			if ev.Type == experience.TypeKnowledgeUsed {
				set = used
			}
			for _, ref := range ev.Refs {
				set[ref.URI] = struct{}{}
				a.Releases[ref.URI] = ref.ReleaseSHA
			}
		case experience.TypeHumanCorrected:
			a.Corrections = append(a.Corrections, *ev)
		case experience.TypeHumanFlagged:
			a.Flags = append(a.Flags, *ev)
		case experience.TypeRunCompleted:
			if s.OutcomeSource == experience.SourceIndependentCheck && a.CheckFailed == nil &&
				ev.Attributes.CheckOutcome == experience.OutcomeFailure && s.Outcome == experience.OutcomeFailure {
				a.CheckFailed = ev
			}
		}
		if ev.Type != experience.TypeToolCompleted && ev.Type != experience.TypeRunCompleted {
			continue
		}
		if ev.ErrorCode == "" {
			continue
		}
		switch ClassifyErrorCode(ev.ErrorCode) {
		case CodeInfra:
			a.HasInfra = true
		case CodeRetrievalEmpty:
			if a.RetrievalEmpty == nil {
				a.RetrievalEmpty = ev
			}
		case CodeKnowledge:
			if a.Stale == nil {
				a.Stale = ev
			}
		default:
			a.UnknownErrors++
		}
	}
	chosen := used
	if len(chosen) == 0 {
		chosen = retrieved
	}
	for uri := range chosen {
		a.Entities = append(a.Entities, uri)
	}
	slices.Sort(a.Entities)
	if len(a.Entities) > MaxEntitiesPerRun {
		a.Entities = a.Entities[:MaxEntitiesPerRun]
	}
	return a
}

// RunReasons lists the reasons a run is classified under, for metrics and the
// status report. A failed or unknown run with no recognised signal is
// outcome_unknown. A run is never given a reason it has no field for.
func RunReasons(run Run) []Reason {
	a := Analyse(run)
	var out []Reason
	if a.Failed && a.RetrievalEmpty != nil {
		out = append(out, ReasonRetrievalEmpty)
	}
	if a.Failed && a.Stale != nil && len(a.Entities) > 0 {
		out = append(out, ReasonStaleRef)
	}
	if a.Failed && a.CheckFailed != nil && len(a.Entities) > 0 {
		out = append(out, ReasonCheckFailed)
	}
	if len(a.Corrections) > 0 {
		out = append(out, ReasonHumanCorrection)
	}
	if len(a.Flags) > 0 {
		out = append(out, ReasonHumanFlag)
	}
	if a.HasInfra {
		out = append(out, ReasonToolInfra)
	}
	if len(out) == 0 && run.Summary.Outcome != experience.OutcomeSuccess {
		out = append(out, ReasonOutcomeUnknown)
	}
	return out
}
