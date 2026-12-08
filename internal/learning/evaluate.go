package learning

import (
	"cmp"
	"maps"
	"slices"
)

// Evaluation is the pure aggregate of a candidate's signals.
type Evaluation struct {
	DistinctRuns   int
	DistinctActors int
	CorrectionRuns int
	Eligible       bool
	Reasons        []string
	Score          int
}

// Evaluate aggregates signals of one signature. Only counted signals count, and
// each run counts once however many events or retries it produced. A
// candidate is eligible when the distinct counted runs reach threshold and at
// least minActors different actors contributed. Every counted signal is a
// knowledge signal, because detectors emit nothing else. Infrastructure and
// unknown failures never reach this function as counted evidence.
func Evaluate(severity Severity, signals []Signal, threshold, minActors int) Evaluation {
	runs, actors, corrections := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	reasons := map[string]struct{}{}
	ambiguous := false
	for _, s := range signals {
		reasons[string(s.Reason)] = struct{}{}
		if !s.Counted {
			ambiguous = true
			continue
		}
		runs[s.RunID] = struct{}{}
		actors[s.ActorID] = struct{}{}
		if s.HasCorrection || s.Reason == ReasonHumanCorrection {
			corrections[s.RunID] = struct{}{}
		}
	}
	minActors = max(minActors, 1)
	ev := Evaluation{DistinctRuns: len(runs), DistinctActors: len(actors), CorrectionRuns: len(corrections)}
	ev.Eligible = ev.DistinctRuns >= threshold && ev.DistinctActors >= minActors
	switch {
	case ev.Eligible:
		reasons[string(ReasonThresholdMet)] = struct{}{}
	case ev.DistinctRuns >= threshold:
		reasons[string(ReasonFewActors)] = struct{}{}
	default:
		reasons[string(ReasonBelowThreshold)] = struct{}{}
	}
	if ambiguous {
		reasons[string(ReasonToolInfra)] = struct{}{}
		reasons[string(ReasonMixedFailures)] = struct{}{}
	}
	ev.Reasons = slices.Sorted(maps.Keys(reasons))
	ev.Score = Score(ev.DistinctRuns, severity, ev.CorrectionRuns)
	return ev
}

// Group is the signals that share one signature.
type Group struct {
	Signature string
	Family    string
	Kind      Kind
	TaskKind  string
	Reason    Reason
	Entity    string
	Release   string
	Severity  Severity
	Signals   []Signal
}

// SignatureOf returns the signature of a signal.
func SignatureOf(s Signal) string {
	return Signature(s.Kind, s.TaskKind, s.Reason, s.Entity, s.Release)
}

// FamilyOf returns the family of a signal.
func FamilyOf(s Signal) string {
	return Family(s.Kind, s.TaskKind, s.Reason, s.Entity)
}

// GroupBySignature partitions signals by signature. The result is ordered by
// signature and signals keep their input order, so grouping is deterministic.
func GroupBySignature(signals []Signal) []Group {
	index := map[string]int{}
	var out []Group
	for _, s := range signals {
		sig := SignatureOf(s)
		i, ok := index[sig]
		if !ok {
			i = len(out)
			index[sig] = i
			out = append(out, Group{
				Signature: sig, Family: FamilyOf(s), Kind: s.Kind, TaskKind: s.TaskKind, Reason: s.Reason,
				Entity: s.Entity, Release: s.Release, Severity: s.Severity,
			})
		}
		out[i].Signals = append(out[i].Signals, s)
	}
	slices.SortFunc(out, func(a, b Group) int { return cmp.Compare(a.Signature, b.Signature) })
	return out
}
