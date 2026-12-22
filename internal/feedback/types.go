package feedback

import (
	"errors"
	"regexp"
	"time"
)

// ClassifierVersion identifies the deterministic rules. Changing a rule needs a
// new version so a stored classification can be traced to the rules that made it.
const ClassifierVersion = "deterministic-1"

// Bounds that no configuration raises.
const (
	// MaxObservationBytes bounds stored feedback text.
	MaxObservationBytes = 4096
	// MaxRelevant bounds one ListRelevantFeedback result.
	MaxRelevant = 20
	// MaxHintExpiry is the furthest expiry a hint may request.
	MaxHintExpiry = 366 * 24 * time.Hour
	// MaxListPage bounds a review list page.
	MaxListPage = 100
)

// Kind is the classified meaning of an observation.
type Kind string

// Kinds.
const (
	KindDomainCorrection     Kind = "domain-correction"
	KindProcedureCorrection  Kind = "procedure-correction"
	KindDataAccessCorrection Kind = "data-access-correction"
	KindUserPreference       Kind = "user-preference"
	KindTaskContext          Kind = "task-context"
	KindTemporaryException   Kind = "temporary-exception"
	KindReviewComment        Kind = "review-comment"
	KindUnknown              Kind = "unknown"
)

var kinds = map[Kind]bool{KindDomainCorrection: true, KindProcedureCorrection: true, KindDataAccessCorrection: true,
	KindUserPreference: true, KindTaskContext: true, KindTemporaryException: true, KindReviewComment: true, KindUnknown: true}

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool { return kinds[k] }

// Durable reports a kind that can be a lead for a knowledge update. Every
// other kind stays local experience or review metadata.
func (k Kind) Durable() bool {
	return k == KindDomainCorrection || k == KindProcedureCorrection || k == KindDataAccessCorrection
}

// Scope is how widely an observation applies.
type Scope string

// Scopes. Team is metadata until ACLs exist: team content never enters a
// workspace-wide index without an explicit workspace-shareable approval.
const (
	ScopeTask      Scope = "task"
	ScopeActor     Scope = "actor"
	ScopeTeam      Scope = "team"
	ScopeWorkspace Scope = "workspace"
)

// Valid reports whether s is a known scope.
func (s Scope) Valid() bool {
	return s == ScopeTask || s == ScopeActor || s == ScopeTeam || s == ScopeWorkspace
}

// Authority is how far the statement is trusted.
type Authority string

// Authorities.
const (
	AuthorityUnverified       Authority = "unverified"
	AuthorityReviewerAttested Authority = "reviewer-attested"
	AuthoritySourceBacked     Authority = "source-backed"
)

// Valid reports whether a is a known authority.
func (a Authority) Valid() bool {
	return a == AuthorityUnverified || a == AuthorityReviewerAttested || a == AuthoritySourceBacked
}

// Status is the lifecycle of the current classification.
type Status string

// Statuses. New means queued: nothing usable was decided yet.
const (
	StatusNew        Status = "new"
	StatusClassified Status = "classified"
	StatusLinked     Status = "linked"
	StatusDismissed  Status = "dismissed"
	StatusExpired    Status = "expired"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case StatusNew, StatusClassified, StatusLinked, StatusDismissed, StatusExpired:
		return true
	}
	return false
}

// Channel is how the observation reached the factory.
type Channel string

// Channels. The transport sets it, never the client.
const (
	ChannelMCP        Channel = "mcp"
	ChannelHTTP       Channel = "http"
	ChannelExperience Channel = "experience"
	ChannelPRDiff     Channel = "pr-diff"
	ChannelReviewer   Channel = "reviewer"
)

// Classifier names who made a classification.
type Classifier string

// Classifiers.
const (
	ClassifierDeterministic Classifier = "deterministic"
	ClassifierModel         Classifier = "model"
	ClassifierReviewer      Classifier = "reviewer"
	ClassifierOperator      Classifier = "operator"
	ClassifierSystem        Classifier = "system"
	ClassifierValidator     Classifier = "evidence-validator"
	ClassifierRetention     Classifier = "retention"
)

// Disposition is what became of a feedback in a proposal.
type Disposition string

// Dispositions.
const (
	DispositionConsidered Disposition = "considered"
	DispositionCited      Disposition = "cited"
	DispositionMerged     Disposition = "merged"
	DispositionRejected   Disposition = "rejected"
	DispositionSuperseded Disposition = "superseded"
	DispositionDuplicate  Disposition = "duplicate"
)

// Screen is the injection screen result.
const (
	ScreenClean      = "clean"
	ScreenSuspicious = "injection-suspected"
)

// Hints are client suggestions. They are untrusted and can only narrow.
type Hints struct {
	Kind       string `json:"kind,omitempty"`
	Scope      string `json:"scope,omitempty"`
	ScopeID    string `json:"scope_id,omitempty"`
	ValidUntil string `json:"valid_until,omitempty"`
}

// Classification is one row of the append-only history.
type Classification struct {
	Seq            int        `json:"seq"`
	Kind           Kind       `json:"kind"`
	Scope          Scope      `json:"scope"`
	ScopeID        string     `json:"scope_id"`
	ValidFrom      time.Time  `json:"valid_from"`
	ValidUntil     *time.Time `json:"valid_until,omitempty"`
	Authority      Authority  `json:"authority"`
	Reason         string     `json:"confidence_reason"`
	Status         Status     `json:"status"`
	Classifier     Classifier `json:"classifier"`
	Version        string     `json:"classifier_version"`
	DecidedBy      string     `json:"decided_by,omitempty"`
	ReasonCode     string     `json:"reason_code,omitempty"`
	Note           string     `json:"note,omitempty"`
	PolicyOwner    string     `json:"policy_owner,omitempty"`
	EvidenceDigest string     `json:"evidence_digest,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Learnable reports whether the observation may be offered to the curator as a
// lead. It is a lead only: a proposal still needs authoritative evidence. A
// team-scoped or personal item, a temporary exception, a review comment and an
// unknown item are never learnable, and neither is one that expired, was
// dismissed or is still queued.
func (c Classification) Learnable(now time.Time) bool {
	if !c.Kind.Durable() || c.Scope != ScopeWorkspace {
		return false
	}
	if c.Status != StatusClassified && c.Status != StatusLinked {
		return false
	}
	if c.ValidFrom.After(now) {
		return false
	}
	return c.ValidUntil == nil || c.ValidUntil.After(now)
}

// Record is an observation with its current classification.
type Record struct {
	ID             string         `json:"id"`
	KnowledgeURI   string         `json:"knowledge_uri"`
	Revision       string         `json:"observed_release"`
	RunID          string         `json:"run_id,omitempty"`
	ActorID        string         `json:"actor_id"`
	ActorRole      string         `json:"actor_role"`
	Channel        Channel        `json:"channel"`
	SourceEventID  string         `json:"source_event_id"`
	ReceivedAt     time.Time      `json:"received_at"`
	ExpiresAt      *time.Time     `json:"expires_at,omitempty"`
	Screen         string         `json:"screen"`
	ContentRemoved bool           `json:"content_removed,omitempty"`
	Observation    string         `json:"observation,omitempty"`
	Class          Classification `json:"classification"`
	Links          []LinkView     `json:"links,omitempty"`
}

// LinkView is one proposal link of a feedback.
type LinkView struct {
	ProposalID  string      `json:"proposal_id"`
	Disposition Disposition `json:"disposition"`
	GapID       string      `json:"gap_id,omitempty"`
}

// Ack is the only thing a submitting agent reads back.
type Ack struct {
	ID        string `json:"id"`
	Status    Status `json:"status"`
	Duplicate bool   `json:"duplicate,omitempty"`
}

// Errors. Handlers translate them to stable codes and never echo input.
var (
	// ErrNotFound is a missing or other-workspace object. The two are the same
	// answer on purpose.
	ErrNotFound = errors.New("feedback not found")
	// ErrConflict is an idempotency key reused with different content.
	ErrConflict = errors.New("feedback idempotency key reused with different content")
	// ErrSecret means the text held a credential. Only a redacted audit row was kept.
	ErrSecret = errors.New("feedback contained a secret and was rejected")
	// ErrActorRequired is a credential without a stable actor identity.
	ErrActorRequired = errors.New("a stable actor identity is required")
	// ErrForbidden is a caller that may not do this.
	ErrForbidden = errors.New("feedback action is not permitted")
	// ErrNotConfigured means the store is missing.
	ErrNotConfigured = errors.New("feedback is not configured")
)

// InputError is a rejected submission with a stable machine code.
type InputError struct{ Code string }

// Error returns the input error code.
func (e *InputError) Error() string { return "invalid feedback: " + e.Code }

func invalid(code string) error { return &InputError{Code: code} }

// Stable input error codes.
const (
	CodeInvalidURI      = "invalid_uri"
	CodeInvalidRelease  = "invalid_release"
	CodeUnknownRelease  = "unknown_release"
	CodeInvalidRun      = "invalid_run"
	CodeRunNotOwned     = "run_not_owned"
	CodeEmpty           = "empty_observation"
	CodeTooLong         = "observation_too_long"
	CodeInvalidText     = "invalid_text"
	CodeInvalidEventID  = "invalid_event_id"
	CodeInvalidHint     = "invalid_hint"
	CodeInvalidDecision = "invalid_decision"
)

var (
	uriPattern     = regexp.MustCompile(`^kb://[A-Za-z0-9._~/@:+%-]{1,490}$`)
	runPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	releasePattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	eventPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:#-]{0,127}$`)
	teamPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$`)
	reasonPattern  = regexp.MustCompile(`^[a-z0-9-]{3,48}$`)
)
