package learning

import (
	"time"
)

// DetectorVersion identifies the signature and classification rules. Changing
// either requires a new version, which starts a separate checkpoint and a
// separate candidate namespace.
const DetectorVersion = 1

// Kind is the closed set of candidate kinds.
type Kind string

// Candidate kinds.
const (
	KindRetrievalMiss    Kind = "retrieval-miss"
	KindRecurringFailure Kind = "recurring-knowledge-failure"
	KindHumanCorrection  Kind = "human-correction"
	// KindHumanFlag is a recurring human.flagged signal (ADR 0025): the agent
	// saw a person re-ask, show frustration or say knowledge was wrong or
	// missing. It is weaker evidence than a correction, so its policy has a
	// higher threshold and its own distinct-actor floor.
	KindHumanFlag            Kind = "human-flag"
	KindRepeatedToolMisuse   Kind = "repeated-tool-misuse"
	KindDrift                Kind = "drift"
	KindProcedureOpportunity Kind = "procedure-opportunity"
	// KindConflict is an unresolved disagreement between claims of approved
	// knowledge (knowledge lifecycle). It is deterministic, like drift.
	KindConflict Kind = "knowledge-conflict"
)

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool {
	switch k {
	case KindRetrievalMiss, KindRecurringFailure, KindHumanCorrection, KindHumanFlag,
		KindRepeatedToolMisuse, KindDrift, KindProcedureOpportunity, KindConflict:
		return true
	}
	return false
}

// Status is the candidate lifecycle: observed, eligible, linked, dismissed or
// expired. Only eligible candidates of a gap-creating kind are linked.
type Status string

// Candidate statuses.
const (
	StatusObserved  Status = "observed"
	StatusEligible  Status = "eligible"
	StatusLinked    Status = "linked"
	StatusDismissed Status = "dismissed"
	StatusExpired   Status = "expired"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case StatusObserved, StatusEligible, StatusLinked, StatusDismissed, StatusExpired:
		return true
	}
	return false
}

// Reason is a stable machine code. Signal reasons say why a run is evidence.
// Status reasons say why a candidate is or is not eligible.
type Reason string

// Signal reasons. RetrievalEmpty, StaleRef, CheckFailed and HumanCorrection are
// knowledge signals. ToolInfra and OutcomeUnknown never make a candidate
// eligible on their own.
const (
	ReasonRetrievalEmpty  Reason = "retrieval_empty"
	ReasonStaleRef        Reason = "stale_ref"
	ReasonCheckFailed     Reason = "check_failed"
	ReasonHumanCorrection Reason = "human_correction"
	ReasonHumanFlag       Reason = "human_flag"
	ReasonToolInfra       Reason = "tool_infra"
	ReasonOutcomeUnknown  Reason = "outcome_unknown"
)

// Source-drift reasons (source connectors). They come from a source change, not from an
// agent run, so they are never counted as a knowledge failure signal.
const (
	ReasonSourceChanged    Reason = "source_changed"
	ReasonSourceDeleted    Reason = "source_deleted"
	ReasonSourcePermission Reason = "source_permission"
)

// ReasonConflictUnresolved is the signal of a claim conflict (knowledge lifecycle).
const ReasonConflictUnresolved Reason = "conflict_unresolved"

// Status reasons.
const (
	ReasonBelowThreshold Reason = "below_threshold"
	ReasonThresholdMet   Reason = "threshold_met"
	ReasonFewActors      Reason = "few_distinct_actors"
	ReasonMixedFailures  Reason = "mixed_failures"
	ReasonNotInWindow    Reason = "window_elapsed"
)

// Procedure reasons (procedure mining). ReasonProcedureProven is the signal class of a run
// whose action pattern is backed by an independent objective check. The rest
// are status reasons recorded on a procedure candidate.
const (
	ReasonProcedureProven   Reason = "procedure_proven"
	ReasonProofDuplicate    Reason = "proof_duplicate"
	ReasonCounterexample    Reason = "procedure_counterexample"
	ReasonProcedureConflict Reason = "procedure_conflict"
	ReasonNoProof           Reason = "proof_below_threshold"
)

// Knowledge reports whether r is a signal that points at knowledge.
func (r Reason) Knowledge() bool {
	switch r {
	case ReasonRetrievalEmpty, ReasonStaleRef, ReasonCheckFailed, ReasonHumanCorrection, ReasonHumanFlag:
		return true
	}
	return false
}

// Severity is assigned by trusted detector policy, never by an agent claim.
type Severity string

// Severities.
const (
	SeverityHigh   Severity = "high"
	SeverityMedium Severity = "medium"
	SeverityLow    Severity = "low"
)

// Candidate is the LearningCandidate contract. SignalIDs are experience event
// IDs and are filled only on detail reads. Everything here is untrusted
// metadata: it cannot publish and cannot call a source.
type Candidate struct {
	ID               string    `json:"id"`
	WorkspaceID      string    `json:"-"`
	DetectorVersion  int       `json:"detector_version"`
	Kind             Kind      `json:"kind"`
	Signature        string    `json:"signature"`
	Family           string    `json:"family"`
	Scope            string    `json:"scope"`
	FailureClass     Reason    `json:"failure_class"`
	Entity           string    `json:"entity"`
	ObservedRelease  string    `json:"observed_release"`
	WindowStart      time.Time `json:"window_start"`
	FirstSeen        time.Time `json:"first_seen"`
	LastSeen         time.Time `json:"last_seen"`
	DistinctRunCount int       `json:"distinct_run_count"`
	DistinctActors   int       `json:"distinct_actor_count"`
	CorrectionRuns   int       `json:"correction_run_count"`
	SignalCount      int       `json:"signal_count"`
	SignalIDs        []string  `json:"signal_ids,omitempty"`
	Severity         Severity  `json:"severity"`
	Score            int       `json:"score"`
	Status           Status    `json:"status"`
	ReasonCodes      []string  `json:"reason_codes"`
	PriorCandidateID string    `json:"prior_candidate_id,omitempty"`
	// FindingKind and Support are derived on read (Label) and never stored.
	// They are labels for a reviewer and do not change eligibility.
	FindingKind FindingKind `json:"finding_kind,omitempty"`
	Support     *Support    `json:"support,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

// Signal is one piece of run evidence a detector emits. It carries identifiers
// and enumerated values only. There is no free-text field.
type Signal struct {
	Kind Kind
	// Reason is the failure class and is part of the signature.
	Reason Reason
	// TaskKind is the scope of the run.
	TaskKind string
	// Entity is the knowledge URI the evidence points at, or EntityNone.
	Entity string
	// Release is the observed knowledge release or experience.Unknown.
	Release string
	RunID   string
	ActorID string
	// EventID is the experience event that evidences the signal.
	EventID    string
	OccurredAt time.Time
	// Counted is false for a signal recorded as ambiguous, for example a
	// retrieval miss in a run that also had an infrastructure failure.
	Counted bool
	// HasCorrection marks that the run also had a human correction.
	HasCorrection bool
	Severity      Severity
}

// EntityNone is the entity of a signal that points at no specific knowledge.
const EntityNone = "none"

// Weights of the deterministic score. The score orders work. It is not a
// probability and says nothing about how likely a hypothesis is to be true.
const (
	RunWeight        = 10
	MaxScoredRuns    = 5
	SeverityHighW    = 20
	SeverityMediumW  = 10
	CorrectionWeight = 10
)

// Score is min(5, distinct_runs)*10 + severity_weight + correction_weight.
func Score(distinctRuns int, sev Severity, correctionRuns int) int {
	n := max(min(distinctRuns, MaxScoredRuns), 0)
	score := n * RunWeight
	switch sev {
	case SeverityHigh:
		score += SeverityHighW
	case SeverityMedium:
		score += SeverityMediumW
	}
	if correctionRuns >= 1 {
		score += CorrectionWeight
	}
	return score
}

// KindSpec is the trusted policy of one candidate kind.
type KindSpec struct {
	Kind Kind
	// CreatesGap is true when an eligible candidate becomes a gap through the
	// normal intake and investigation path. False kinds stay eligible for the
	// spec named in Handoff.
	CreatesGap bool
	// Handoff names the owner of a kind that does not create a gap.
	Handoff string
	// Threshold is the default number of distinct counted runs.
	Threshold int
	// ActorsOptional means the distinct-actor requirement does not apply to
	// this kind. Actor count is still recorded as a signal.
	ActorsOptional bool
	// MinActors is a floor on distinct actors that applies whatever the
	// workspace's min_distinct_actors says. Zero means no floor.
	MinActors int
}

// DefaultKinds returns the policy of each kind. Only knowledge hypotheses
// create gaps. Procedure opportunities, tool misuse and drift are passed on.
func DefaultKinds() map[Kind]KindSpec {
	return map[Kind]KindSpec{
		KindRetrievalMiss:    {Kind: KindRetrievalMiss, CreatesGap: true, Threshold: 3},
		KindRecurringFailure: {Kind: KindRecurringFailure, CreatesGap: true, Threshold: 3},
		KindHumanCorrection:  {Kind: KindHumanCorrection, CreatesGap: true, Threshold: 2},
		// A flag is the agent's inference about a person, so it needs three
		// distinct runs from at least two actors, even where the workspace
		// accepts one actor for other kinds.
		KindHumanFlag:          {Kind: KindHumanFlag, CreatesGap: true, Threshold: 3, MinActors: 2},
		KindRepeatedToolMisuse: {Kind: KindRepeatedToolMisuse, Handoff: "learning-metrics", Threshold: 3},
		// A source change is deterministic evidence, so one change makes a drift
		// candidate eligible. It becomes a gap only when drift_creates_gap is on.
		KindDrift: {Kind: KindDrift, Handoff: "sources", Threshold: 1, ActorsOptional: true},
		// A conflict is deterministic and always becomes a gap: the owner or a
		// reviewed correction resolves it, so there is nothing to wait for.
		KindConflict:             {Kind: KindConflict, CreatesGap: true, Threshold: 1, ActorsOptional: true},
		KindProcedureOpportunity: {Kind: KindProcedureOpportunity, Handoff: "procedure-mining", Threshold: 3, ActorsOptional: true},
	}
}
