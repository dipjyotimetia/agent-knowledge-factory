package learning

import (
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
)

// Detector turns one run into zero or more signals. Detect is pure: it reads
// only the run it is given, performs no I/O and returns the same signals for
// the same run. A detector decides what a signal means. The shared scanner
// decides when signals become a candidate and a gap.
type Detector interface {
	// Name is a stable low-cardinality identifier.
	Name() string
	Detect(Run) []Signal
}

// DefaultDetectors returns the learning discovery detectors.
func DefaultDetectors() []Detector {
	return []Detector{RetrievalMissDetector{}, KnowledgeFailureDetector{}, CorrectionDetector{}, FlagDetector{}, FeedbackDetector{}}
}

// severityOf is the trusted severity policy. An agent cannot influence it.
func severityOf(reason Reason) Severity {
	if reason == ReasonStaleRef {
		return SeverityHigh
	}
	return SeverityMedium
}

func release(a Analysis, s experience.Summary, entity string) string {
	if r, ok := a.Releases[entity]; ok && SafeRelease(r) != "unknown" {
		return r
	}
	return SafeRelease(s.ActiveRevision)
}

func base(run Run, a Analysis, kind Kind, reason Reason, ev *experience.StoredEvent) Signal {
	return Signal{
		Kind: kind, Reason: reason, TaskKind: SafeTask(run.Summary.TaskKind),
		RunID: run.Summary.RunID, ActorID: run.Summary.ActorID,
		EventID: ev.ID, OccurredAt: ev.OccurredAt, Counted: true,
		HasCorrection: len(a.Corrections) > 0, Severity: severityOf(reason),
	}
}

// RetrievalMissDetector reports a failed run in which a retrieval returned
// nothing. Infrastructure failure in the same run makes the miss ambiguous: an
// outage can also produce an empty result. The signal is then recorded and not
// counted.
type RetrievalMissDetector struct{}

// Name implements Detector.
func (RetrievalMissDetector) Name() string { return "retrieval-miss" }

// Detect implements Detector.
func (RetrievalMissDetector) Detect(run Run) []Signal {
	a := Analyse(run)
	if !a.Failed || a.RetrievalEmpty == nil {
		return nil
	}
	sig := base(run, a, KindRetrievalMiss, ReasonRetrievalEmpty, a.RetrievalEmpty)
	sig.Entity = EntityNone
	sig.Release = SafeRelease(run.Summary.ActiveRevision)
	sig.Counted = !a.HasInfra
	return []Signal{sig}
}

// KnowledgeFailureDetector reports a failed run that cited knowledge and
// either hit a stale or wrong guidance error or failed an independent task
// check. A failure after retrieval alone is correlation, so a failed run with
// neither signal produces nothing. An independent check that failed in a run
// with an infrastructure error is ambiguous and not counted.
type KnowledgeFailureDetector struct{}

// Name implements Detector.
func (KnowledgeFailureDetector) Name() string { return "recurring-knowledge-failure" }

// Detect implements Detector.
func (KnowledgeFailureDetector) Detect(run Run) []Signal {
	a := Analyse(run)
	if !a.Failed || len(a.Entities) == 0 {
		return nil
	}
	var out []Signal
	if a.Stale != nil {
		for _, entity := range a.Entities {
			sig := base(run, a, KindRecurringFailure, ReasonStaleRef, a.Stale)
			sig.Entity, sig.Release = SafeEntity(entity), release(a, run.Summary, entity)
			out = append(out, sig)
		}
	}
	if a.CheckFailed != nil {
		for _, entity := range a.Entities {
			sig := base(run, a, KindRecurringFailure, ReasonCheckFailed, a.CheckFailed)
			sig.Entity, sig.Release = SafeEntity(entity), release(a, run.Summary, entity)
			sig.Counted = !a.HasInfra
			out = append(out, sig)
		}
	}
	return out
}

// CorrectionDetector reports a run in which a human corrected the agent. The
// correction text is never read. The scoped type is the task kind and the
// knowledge the run cited. A correction is evidence regardless of how the run
// ended.
type CorrectionDetector struct{}

// Name implements Detector.
func (CorrectionDetector) Name() string { return "human-correction" }

// Detect implements Detector.
func (CorrectionDetector) Detect(run Run) []Signal {
	a := Analyse(run)
	if run.Corrections != nil {
		// A correction whose feedback was classified as local (a preference, a
		// task note, an exception, a review comment, unknown or queued) is not
		// a hypothesis about shared knowledge and is not counted.
		kept := a.Corrections[:0:0]
		for _, ev := range a.Corrections {
			if run.Corrections[ev.ID] != ClassLocal {
				kept = append(kept, ev)
			}
		}
		a.Corrections = kept
	}
	if len(a.Corrections) == 0 {
		return nil
	}
	first := a.Corrections[0]
	entities := a.Entities
	if len(entities) == 0 {
		entities = []string{EntityNone}
	}
	out := make([]Signal, 0, len(entities))
	for _, entity := range entities {
		sig := base(run, a, KindHumanCorrection, ReasonHumanCorrection, &first)
		sig.Entity = SafeEntity(entity)
		sig.Release = release(a, run.Summary, entity)
		out = append(out, sig)
	}
	return out
}

// FlagDetector reports a run in which the agent raised a human.flagged
// signal (ADR 0025). The flag carries no knowledge references of its own: it
// is attributed to the knowledge the run cited, or to no entity. However many
// flags a run raised, it yields one signal per entity, and Evaluate counts the
// run once. A run with an infrastructure failure is recorded and not counted,
// because the person's frustration may be about the outage.
type FlagDetector struct{}

// Name implements Detector.
func (FlagDetector) Name() string { return "human-flag" }

// Detect implements Detector.
func (FlagDetector) Detect(run Run) []Signal {
	a := Analyse(run)
	if len(a.Flags) == 0 {
		return nil
	}
	first := a.Flags[0]
	entities := a.Entities
	if len(entities) == 0 {
		entities = []string{EntityNone}
	}
	out := make([]Signal, 0, len(entities))
	for _, entity := range entities {
		sig := base(run, a, KindHumanFlag, ReasonHumanFlag, &first)
		sig.Entity = SafeEntity(entity)
		sig.Release = release(a, run.Summary, entity)
		sig.Counted = !a.HasInfra
		out = append(out, sig)
	}
	return out
}

// DetectAll runs every detector over one run in order. The result order is
// deterministic.
func DetectAll(detectors []Detector, run Run) []Signal {
	var out []Signal
	for _, d := range detectors {
		out = append(out, d.Detect(run)...)
	}
	return out
}
