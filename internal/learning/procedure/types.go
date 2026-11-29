package procedure

import (
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
)

// ScopeWorkspace is the only scope level: the first release shares knowledge
// per workspace. The cited knowledge entities narrow a pattern further.
const ScopeWorkspace = "workspace"

// Result categories of an action. A failure never reaches a candidate shape: a
// retried failure is dropped and an unrecovered one excludes the run.
const (
	ResultOK = "ok"
)

// MaxSteps bounds the length of a pattern.
const MaxSteps = 12

// ActionShape is one step of a pattern. It names an allowed tool and the
// identifiers of its purpose and parameter schema from trusted configuration.
// It holds no argument and no result.
type ActionShape struct {
	Index       int    `json:"index"`
	Tool        string `json:"tool"`
	Purpose     string `json:"purpose,omitempty"`
	ParamSchema string `json:"param_schema,omitempty"`
	// After lists the indexes of the steps this one depends on, in canonical
	// order. It is the implicit previous step unless the run declares an
	// explicit parent span.
	After  []int  `json:"after"`
	Result string `json:"result"`
}

// Role is how a run counts toward a pattern.
type Role string

// Roles.
const (
	RoleNone            Role = ""
	RoleSuccess         Role = "success"
	RoleCounterexample  Role = "counterexample"
	RoleDuplicateProof  Role = "duplicate-proof"
	CounterCheckFailed       = "check-failed"
	CounterHumanCorrect      = "human-correction"
)

// Exclusion is why a run is not evidence for any pattern. The codes are fixed
// words and low cardinality.
type Exclusion string

// Exclusion reasons.
const (
	ExcludedIncomplete    Exclusion = "incomplete"
	ExcludedConflict      Exclusion = "conflict"
	ExcludedCancelled     Exclusion = "cancelled"
	ExcludedOutcome       Exclusion = "outcome_unknown"
	ExcludedSelfReported  Exclusion = "self_reported"
	ExcludedNoProof       Exclusion = "no_proof"
	ExcludedInconsistent  Exclusion = "proof_inconsistent"
	ExcludedNoTask        Exclusion = "no_task"
	ExcludedUnknownTool   Exclusion = "unknown_tool"
	ExcludedPrivileged    Exclusion = "privileged_tool"
	ExcludedToolOutcome   Exclusion = "tool_outcome_unknown"
	ExcludedToolFailure   Exclusion = "unrecovered_tool_failure"
	ExcludedTooManySteps  Exclusion = "too_many_steps"
	ExcludedOtherPattern  Exclusion = "failed_other_pattern"
	ExcludedLocalFeedback Exclusion = "local_feedback"
)

// Observation is ProcedureObservation: what one run contributes. It carries
// abstract shapes only.
type Observation struct {
	RunID          string        `json:"run_id"`
	ActorID        string        `json:"actor_id"`
	TaskKind       string        `json:"task_kind"`
	AgentVersion   string        `json:"agent_version"`
	ReleaseID      string        `json:"release_id"`
	Scope          string        `json:"scope"`
	Entities       []string      `json:"entities"`
	Steps          []ActionShape `json:"steps"`
	OutcomeProofID string        `json:"outcome_proof_id"`
	Duration       time.Duration `json:"duration"`
	ObservedAt     time.Time     `json:"observed_at"`

	// EventID is the run.completed event that carries the proof.
	EventID string `json:"event_id"`
	// Role and CounterKind say how the run counts. Excluded is set when it does
	// not count at all.
	Role        Role      `json:"role"`
	CounterKind string    `json:"counter_kind,omitempty"`
	Excluded    Exclusion `json:"excluded,omitempty"`
	// Pattern is the digest of task, scope, entities and canonical steps.
	Pattern string `json:"pattern"`
	// Signature is the shared learning candidate signature of the pattern.
	Signature string `json:"signature"`
	// HadTools is true when the run reported any tool call. It keeps the
	// exclusion counters from counting runs that are not procedures at all.
	HadTools bool `json:"had_tools"`
}

// Candidate is ProcedureCandidate with its uncertainty and synthesis state.
type Candidate struct {
	CandidateID            string          `json:"candidate_id"`
	Signature              string          `json:"signature"`
	TaskKind               string          `json:"task_kind"`
	Scope                  string          `json:"scope"`
	Entities               []string        `json:"entities"`
	Steps                  []ActionShape   `json:"steps"`
	DistinctSuccessRuns    int             `json:"distinct_success_runs"`
	DistinctActors         int             `json:"distinct_actors"`
	FailureCounterexamples int             `json:"failure_counterexamples"`
	Competing              int             `json:"competing_procedures"`
	SourceEvidenceIDs      []string        `json:"source_evidence_ids"`
	ExistingSkillRefs      []string        `json:"existing_skill_refs"`
	Status                 learning.Status `json:"status"`
	Escalated              bool            `json:"escalated"`
	// SuccessLowerPct is the lower bound of a 95 percent Wilson interval on the
	// share of observed runs that passed. It is an uncertainty figure and says
	// nothing about why runs passed.
	SuccessLowerPct int      `json:"success_lower_bound_pct"`
	Note            string   `json:"note"`
	Receipt         *Receipt `json:"synthesis,omitempty"`
}

// Note is recorded on every candidate. It is fixed text.
const Note = "Observed correlation across distinct runs with independent checks. It does not show that these steps caused the result."

// Receipt is the synthesis receipt of a candidate.
type Receipt struct {
	ID              string     `json:"id"`
	GapID           string     `json:"gap_id,omitempty"`
	ProposalID      string     `json:"proposal_id,omitempty"`
	Status          string     `json:"status"`
	Decision        string     `json:"decision,omitempty"`
	TargetPaths     []string   `json:"target_paths"`
	SupportRuns     int        `json:"support_runs"`
	Counterexamples int        `json:"counterexamples"`
	Effectiveness   string     `json:"effectiveness"`
	Recurrences     int        `json:"recurrence_count"`
	LastRecurrence  *time.Time `json:"last_recurrence_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}
