package learning

import "slices"

// FindingKind is the reviewer-facing label of a learning finding (ADR 0025,
// item 2). It is derived from typed candidate fields on read and is never
// stored, never sent by a client and never changes eligibility: a candidate
// becomes a gap by its Kind, threshold and actor count alone.
type FindingKind string

// Finding kinds.
const (
	// FindingWorkflow is a repeated way of working: a procedure opportunity.
	FindingWorkflow FindingKind = "workflow"
	// FindingDomain is a hypothesis about shared domain knowledge: a retrieval
	// miss, a recurring knowledge failure, a human correction or flag, source
	// drift or a claim conflict.
	FindingDomain FindingKind = "domain"
	// FindingStandardWork is the same failure class recurring across several
	// task kinds, a rule every agent should follow. It needs a cross-task
	// grouping that does not exist yet, so no candidate carries it today.
	FindingStandardWork FindingKind = "standard-work"
	// FindingPreference is a person's own preference (feedback kind
	// user-preference). It is never proposed as shared knowledge. Local
	// feedback does not become a candidate, so no candidate carries it today.
	// The name avoids "memory", which ADR 0009 uses for non-skill Git pages.
	FindingPreference FindingKind = "preference"
	// FindingDropped is a finding that leads to no knowledge change here: one
	// handed off elsewhere (tool misuse), dismissed, or expired below threshold.
	FindingDropped FindingKind = "dropped"
)

// Valid reports whether k is a known finding kind.
func (k FindingKind) Valid() bool {
	switch k {
	case FindingWorkflow, FindingDomain, FindingStandardWork, FindingPreference, FindingDropped:
		return true
	}
	return false
}

// FindingOf labels a candidate. A dismissed or expired candidate is dropped
// whatever its kind; otherwise the label follows the kind.
func FindingOf(c Candidate) FindingKind {
	if c.Status == StatusDismissed || c.Status == StatusExpired {
		return FindingDropped
	}
	switch c.Kind {
	case KindProcedureOpportunity:
		return FindingWorkflow
	case KindRetrievalMiss, KindRecurringFailure, KindHumanCorrection, KindHumanFlag, KindDrift, KindConflict:
		return FindingDomain
	}
	return FindingDropped
}

// Support is the breakdown of what backs a candidate, in the shape of the
// reference design's support check: distinct people, a person's signal, a
// source and an independent check. Score orders work for a reviewer. Like
// learning.Score it is not a probability and says nothing about how likely
// the hypothesis is to be true, and it does not change eligibility.
type Support struct {
	// Actors is the number of distinct actors with a counted signal.
	Actors int `json:"distinct_actors"`
	// Flagged is true when a person signalled the problem: a human correction
	// in at least one counted run, or a human-flag candidate.
	Flagged bool `json:"flagged"`
	// Sourced is true for deterministic, source-backed evidence: source drift
	// or a claim conflict in approved knowledge.
	Sourced bool `json:"source_backed"`
	// Checked is true when an independent task check failed.
	Checked bool `json:"check_failed"`
	// Score is Actors plus one for each of Flagged, Sourced and Checked.
	Score int `json:"score"`
}

// SupportOf derives the support of a candidate from its typed fields.
func SupportOf(c Candidate) Support {
	s := Support{
		Actors:  max(c.DistinctActors, 0),
		Flagged: c.CorrectionRuns > 0 || c.Kind == KindHumanCorrection || c.Kind == KindHumanFlag,
		Sourced: c.Kind == KindDrift || c.Kind == KindConflict,
		Checked: c.FailureClass == ReasonCheckFailed || slices.Contains(c.ReasonCodes, string(ReasonCheckFailed)),
	}
	s.Score = s.Actors
	for _, b := range []bool{s.Flagged, s.Sourced, s.Checked} {
		if b {
			s.Score++
		}
	}
	return s
}

// Label fills the derived FindingKind and Support of c.
func (c *Candidate) Label() {
	sup := SupportOf(*c)
	c.FindingKind, c.Support = FindingOf(*c), &sup
}
