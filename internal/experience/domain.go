package experience

import (
	"regexp"
	"time"
)

// SchemaVersion is the only envelope version accepted today.
const SchemaVersion = 1

// ReducerVersion identifies the reduction algorithm stored with a summary.
const ReducerVersion = 1

// MaxCorrectionBytes bounds optional correction text.
const MaxCorrectionBytes = 2048

// MaxRefs bounds knowledge references per event.
const MaxRefs = 20

// EventType is the closed set of normalised event types.
type EventType string

// Event types.
const (
	TypeRunStarted         EventType = "run.started"
	TypeKnowledgeRetrieved EventType = "knowledge.retrieved"
	TypeKnowledgeUsed      EventType = "knowledge.used"
	TypeToolCompleted      EventType = "tool.completed"
	TypeHumanCorrected     EventType = "human.corrected"
	// TypeHumanFlagged is the thin Andon signal (ADR 0025): the agent saw the
	// person re-ask, show frustration or say the knowledge was wrong or
	// missing. It carries an enumerated FlagReason and nothing else: no text
	// and no knowledge references.
	TypeHumanFlagged EventType = "human.flagged"
	TypeRunCompleted EventType = "run.completed"
)

var eventTypes = map[EventType]int{
	TypeRunStarted: 0, TypeKnowledgeRetrieved: 1, TypeKnowledgeUsed: 2,
	TypeToolCompleted: 3, TypeHumanCorrected: 4, TypeHumanFlagged: 5, TypeRunCompleted: 6,
}

// FlagReason is the closed set of reasons of a human.flagged event.
type FlagReason string

// Flag reasons.
const (
	FlagFrustration      FlagReason = "frustration"
	FlagReAsk            FlagReason = "re_ask"
	FlagKnowledgeWrong   FlagReason = "knowledge_wrong"
	FlagKnowledgeMissing FlagReason = "knowledge_missing"
)

// FlagReasons lists every flag reason in a stable order.
var FlagReasons = []FlagReason{FlagFrustration, FlagReAsk, FlagKnowledgeWrong, FlagKnowledgeMissing}

// Valid reports whether r is a known flag reason.
func (r FlagReason) Valid() bool {
	switch r {
	case FlagFrustration, FlagReAsk, FlagKnowledgeWrong, FlagKnowledgeMissing:
		return true
	}
	return false
}

// Valid reports whether t is a known event type.
func (t EventType) Valid() bool { _, ok := eventTypes[t]; return ok }

// rank orders event types for deterministic tie-breaking.
func (t EventType) rank() int { return eventTypes[t] }

// Outcome is a task or tool result. Absence of an error is never success.
type Outcome string

// Outcomes.
const (
	OutcomeSuccess   Outcome = "success"
	OutcomeFailure   Outcome = "failure"
	OutcomeCancelled Outcome = "cancelled"
	OutcomeUnknown   Outcome = "unknown"
)

// Valid reports whether o is a known outcome.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomeSuccess, OutcomeFailure, OutcomeCancelled, OutcomeUnknown:
		return true
	}
	return false
}

// OutcomeSource records how a run outcome was established.
type OutcomeSource string

// Outcome sources. independent_check means the client supplied a check
// reference and a check result. The factory does not verify the check.
const (
	SourceNone             OutcomeSource = "none"
	SourceAgentReported    OutcomeSource = "agent_reported"
	SourceIndependentCheck OutcomeSource = "independent_check"
)

// Source names the adapter that produced an event.
type Source string

// Event sources.
const (
	SourceNative   Source = "native"
	SourceOTelJSON Source = "otel-json"
)

// KnowledgeRef is an observed reference to knowledge at a release. It is
// provenance the client claims, not proof that the knowledge was used.
type KnowledgeRef struct {
	URI        string `json:"uri"`
	ReleaseSHA string `json:"release_sha"`
}

// Attributes is the typed allowlist of metadata. Unknown keys are rejected at
// decode time, so there is no free-form map to carry unbounded cardinality.
type Attributes struct {
	AgentVersion      string  `json:"agent_version,omitempty"`
	Model             string  `json:"model,omitempty"`
	ToolConfigVersion string  `json:"tool_config_version,omitempty"`
	ActiveRevision    string  `json:"active_revision,omitempty"`
	CheckRef          string  `json:"check_ref,omitempty"`
	CheckOutcome      Outcome `json:"check_outcome,omitempty"`
	TurnCount         *int64  `json:"turn_count,omitempty"`
	RetryCount        *int64  `json:"retry_count,omitempty"`
}

// Envelope is ExperienceEnvelopeV1 as it appears on the wire. Pointer fields
// distinguish an absent field from a zero value. The server assigns
// workspace, actor, received_at and the event UUID; clients cannot supply them.
type Envelope struct {
	SchemaVersion *int64         `json:"schema_version"`
	ClientEventID string         `json:"client_event_id"`
	RunID         string         `json:"run_id"`
	EventType     EventType      `json:"event_type"`
	OccurredAt    string         `json:"occurred_at"`
	Sequence      *int64         `json:"sequence"`
	TraceID       string         `json:"trace_id,omitempty"`
	SpanID        string         `json:"span_id,omitempty"`
	ParentSpanID  string         `json:"parent_span_id,omitempty"`
	TaskKind      string         `json:"task_kind,omitempty"`
	KnowledgeRefs []KnowledgeRef `json:"knowledge_refs,omitempty"`
	ToolName      string         `json:"tool_name,omitempty"`
	Outcome       Outcome        `json:"outcome,omitempty"`
	DurationMS    *int64         `json:"duration_ms,omitempty"`
	InputTokens   *int64         `json:"input_tokens,omitempty"`
	OutputTokens  *int64         `json:"output_tokens,omitempty"`
	ErrorCode     string         `json:"error_code,omitempty"`
	// CorrectionText is optional, untrusted, bounded and stored only when the
	// deployment opts in.
	CorrectionText string `json:"correction_text,omitempty"`
	// FlagReason is required on human.flagged and refused on every other type.
	FlagReason FlagReason  `json:"flag_reason,omitempty"`
	Attributes *Attributes `json:"attributes,omitempty"`
}

// Event is a validated, sanitised, normalised event. It carries no server
// fields; see StoredEvent.
type Event struct {
	ClientEventID  string
	RunID          string
	Type           EventType
	OccurredAt     time.Time
	Sequence       int64
	TraceID        string
	SpanID         string
	ParentSpanID   string
	TaskKind       string
	Refs           []KnowledgeRef
	ToolName       string
	Outcome        Outcome
	DurationMS     *int64
	InputTokens    *int64
	OutputTokens   *int64
	ErrorCode      string
	CorrectionText string
	FlagReason     FlagReason
	Attributes     Attributes
	// TextDropped is set when correction text was supplied but this deployment
	// does not store it.
	TextDropped bool
}

// StoredEvent is an immutable persisted event.
type StoredEvent struct {
	Event
	ID            string
	WorkspaceID   string
	ActorID       string
	OperatorActor string
	ReceivedAt    time.Time
	ExpiresAt     time.Time
	Source        Source
	PayloadDigest string
}

// Status is the per-event ingestion result.
type Status string

// Ingestion statuses.
const (
	StatusAccepted  Status = "accepted"
	StatusDuplicate Status = "duplicate"
	StatusRejected  Status = "rejected"
)

// Receipt is the per-event result of a batch.
type Receipt struct {
	Index         int    `json:"index"`
	ClientEventID string `json:"client_event_id,omitempty"`
	ReceiptID     string `json:"receipt_id"`
	EventID       string `json:"event_id,omitempty"`
	Status        Status `json:"status"`
	// Reason is a stable machine code, never input text.
	Reason string `json:"reason,omitempty"`
}

// Result is the outcome of one committed batch.
type Result struct {
	BatchID  string    `json:"batch_id"`
	Receipts []Receipt `json:"receipts"`
}

// Counts tallies receipts by status.
func (r Result) Counts() (accepted, duplicate, rejected int) {
	for _, receipt := range r.Receipts {
		switch receipt.Status {
		case StatusAccepted:
			accepted++
		case StatusDuplicate:
			duplicate++
		case StatusRejected:
			rejected++
		}
	}
	return
}

var (
	idPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	traceIDPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	spanIDPattern   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	shaPattern      = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	versionPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:+/-]{0,63}$`)
	errorCodeFormat = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)
	uriPattern      = regexp.MustCompile(`^kb://[A-Za-z0-9._~/@:+%-]{1,490}$`)
)

// Unknown is the explicit value for something the client did not report.
const Unknown = "unknown"
