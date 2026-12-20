package curator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Decisions. update, create-skill and retire carry operations. Retire
// tombstones a file. It does not delete it.
const (
	DecisionUpdate       = "update"
	DecisionCreateSkill  = "create-skill"
	DecisionRetire       = "retire"
	DecisionNoChange     = "no-change"
	DecisionInsufficient = "insufficient-evidence"
	DecisionEscalate     = "escalate"
)

// SchemaVersion of ProposalDecision and of the spans-v1 claim shape.
const SchemaVersion = 2

// PromptVersion names the prompt and output contract. It changes whenever the
// prompt text or the strict action schema changes.
const PromptVersion = "akf-curator/3"

// Details of a model-unavailable stop. An outage may clear on its own; a
// refusal is the provider's answer to this request and repeats.
const (
	DetailProviderRefused     = "provider refused the request"
	DetailProviderUnavailable = "the provider stayed unavailable or rate limited"
)

// Abstain reason codes. They are stable, low cardinality and safe to log.
const (
	ReasonBudget           = "budget-exhausted"
	ReasonModelDisabled    = "model-disabled"
	ReasonDataPolicy       = "data-policy"
	ReasonModelUnavailable = "model-unavailable"
	ReasonInvalidOutput    = "invalid-model-output"
	ReasonForbiddenTool    = "forbidden-tool"
	ReasonScope            = "scope-violation"
	ReasonValidation       = "validation-failed"
	ReasonUnsafeOutput     = "unsafe-output"
	ReasonSecondaryOnly    = "secondary-only"
	ReasonConflict         = "conflicting-sources"
	ReasonNoEvidence       = "no-evidence"
	ReasonModelAbstained   = "model-abstained"
	ReasonStaleBase        = "stale-base"
	ReasonReplay           = "replay-mismatch"
	ReasonNotKnowledge     = "not-a-knowledge-change"
	ReasonNoCurator        = "no-curator-configured"
	ReasonNoChange         = "already-correct"
	ReasonDuplicate        = "already-represented"
	ReasonLowValue         = "below-value-threshold"
	// ReasonEnvironment is the model's report that the attempt itself is
	// broken: evidence it cannot read, a missing source, a failing tool. The
	// detail is one of environmentProblems. It says nothing about the
	// evidence, and it repeats until an operator fixes the cause.
	ReasonEnvironment = "environment-problem"
)

// InvestigationContext carries identifiers only. Everything else is read
// through typed, scoped tools, so the workflow history never holds a corpus.
type InvestigationContext struct {
	AttemptID        string   `json:"attempt_id"`
	WorkspaceID      string   `json:"workspace_id"`
	BaseReleaseID    string   `json:"base_release_id"`
	GapID            string   `json:"gap_id"`
	PolicyVersion    string   `json:"policy_version"`
	AllowedSourceIDs []string `json:"allowed_source_ids"`
	ExperienceIDs    []string `json:"experience_ids,omitempty"`
	FeedbackIDs      []string `json:"feedback_ids,omitempty"`
	Budget           Budget   `json:"budget"`
}

// EvidenceSpan is an exact byte range of one pinned source snapshot. The quote
// is not stored: it can be re-read from the snapshot and is checked by hash.
type EvidenceSpan struct {
	SnapshotID  string `json:"snapshot_id"`
	EvidenceID  string `json:"evidence_id"`
	Digest      string `json:"digest"`
	StartByte   int    `json:"start_byte"`
	EndByte     int    `json:"end_byte"`
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	QuoteSHA256 string `json:"quote_sha256"`
}

// Operation is one file change. Replace carries bounded hunks, never a free
// patch. Old content is identified by digest.
type Operation struct {
	Kind      string   `json:"op"`
	Path      string   `json:"path"`
	OldDigest string   `json:"old_digest,omitempty"`
	NewDigest string   `json:"new_digest,omitempty"`
	Hunks     int      `json:"hunks,omitempty"`
	Bytes     int      `json:"bytes"`
	ClaimIDs  []string `json:"claim_ids"`
}

// EvaluationIntent says what the proposal expects to improve. It is a hint for
// the release gate, not a result. A missing test mapping permits publication
// under existing policy but never verification.
type EvaluationIntent struct {
	Queries []string `json:"queries,omitempty"`
	CaseIDs []string `json:"case_ids,omitempty"`
}

// ProposalDecision is the structured result of one investigation. It holds a
// concise evidence-backed summary and no hidden reasoning or prompt text.
type ProposalDecision struct {
	SchemaVersion  int    `json:"schema_version"`
	Decision       string `json:"decision"`
	Method         string `json:"method"` // extractor, model, procedure or none
	AbstainReason  string `json:"abstain_reason,omitempty"`
	ReasonDetail   string `json:"reason_detail,omitempty"`
	Summary        string `json:"summary"`
	Rationale      string `json:"rationale,omitempty"`
	Uncertainty    string `json:"uncertainty,omitempty"`
	Risk           string `json:"risk_level"`
	BaseSHA        string `json:"base_sha"`
	BaseTreeDigest string `json:"base_tree_digest"`
	// Edits and Claims are the grounded change. Edits keep the pre-the agentic curator shape
	// so the review, gate and publication code is shared.
	Edits            []Edit           `json:"edits,omitempty"`
	Claims           []Claim          `json:"claims,omitempty"`
	Operations       []Operation      `json:"operations,omitempty"`
	AffectedURIs     []string         `json:"affected_knowledge_uris,omitempty"`
	EvaluationIntent EvaluationIntent `json:"evaluation_intent"`
	ExperienceIDs    []string         `json:"experience_ids,omitempty"`
	FeedbackIDs      []string         `json:"feedback_ids,omitempty"`
	Conflicts        []string         `json:"conflicts,omitempty"`
	Sources          []Source         `json:"source_revisions,omitempty"`
	TargetPaths      []string         `json:"target_knowledge_paths,omitempty"`
	Model            string           `json:"model,omitempty"`
	PromptVersion    string           `json:"prompt_version,omitempty"`
	Budget           BudgetUse        `json:"budget"`
}

// Actionable reports whether the decision carries edits.
func (d ProposalDecision) Actionable() bool {
	return d.Decision == DecisionUpdate || d.Decision == DecisionCreateSkill || d.Decision == DecisionRetire
}

// Proposal converts the decision into the shared proposal shape that review,
// the gate and publication already consume.
func (d ProposalDecision) Proposal() Proposal {
	p := Proposal{
		Decision:        d.Decision,
		Risk:            d.Risk,
		Model:           d.Model,
		Conflicts:       append([]string(nil), d.Conflicts...),
		TargetPaths:     append([]string(nil), d.TargetPaths...),
		SourceRevisions: append([]Source(nil), d.Sources...),
	}
	if p.Model == "" {
		p.Model = d.Method
	}
	if !d.Actionable() {
		if d.AbstainReason != "" {
			reason := d.AbstainReason
			if d.ReasonDetail != "" {
				reason += ":" + d.ReasonDetail
			}
			p.Conflicts = append(p.Conflicts, reason)
		}
		return p
	}
	p.Edits = append([]Edit(nil), d.Edits...)
	p.Claims = append([]Claim(nil), d.Claims...)
	if d.Method == "extractor" && !declaresContracts(d.Claims) {
		// Extractor edits keep the legacy claim shape and validator. A
		// data-access proposal is already spans-v1 and keeps its spans.
		for i := range p.Edits {
			p.Edits[i].ClaimIDs = nil
		}
		for i, c := range p.Claims {
			p.Claims[i] = Claim{Claim: c.Claim, EvidenceIDs: c.EvidenceIDs}
		}
	}
	if d.Method != "extractor" {
		p.InputTokens = int(min(d.Budget.Tokens, 1<<30))
	}
	return p
}

// PredicateDeclaredBy marks a claim that a pinned descriptor declares a
// data-access contract (data-access contracts). Such a proposal is spans-v1 from the start.
const PredicateDeclaredBy = "is-declared-by"

func declaresContracts(claims []Claim) bool {
	if !Structured(claims) {
		return false
	}
	for _, c := range claims {
		if c.Predicate != PredicateDeclaredBy {
			return false
		}
	}
	return true
}

// Digest is the SHA-256 of the canonical JSON of the decision.
func (d ProposalDecision) Digest() string {
	raw, _ := json.Marshal(d)
	return Sha256Hex(raw)
}

// Sha256Hex returns the lowercase hex SHA-256 of raw.
func Sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// DigestOf returns the canonical "sha256:<hex>" form.
func DigestOf(text string) string { return "sha256:" + Sha256Hex([]byte(text)) }

// Trust maps a server-assigned classification to authority. Source text never
// chooses its own trust.
func Trust(classification string) string {
	switch classification {
	case "contract", "policy":
		return "authoritative"
	default:
		return "secondary"
	}
}

// Authoritative reports whether evidence may justify a normative claim.
func Authoritative(ev Evidence) bool { return Trust(ev.Classification) == "authoritative" }

// SourceDescriptor describes one allowed source without its content.
type SourceDescriptor struct {
	ID             string `json:"id"`
	SnapshotID     string `json:"snapshot_id,omitempty"`
	Location       string `json:"location"`
	Revision       string `json:"revision"`
	Digest         string `json:"digest"`
	Classification string `json:"classification"`
	Trust          string `json:"trust"`
	Scope          string `json:"scope"`
	Bytes          int    `json:"bytes"`
	// ContentAvailable is false for evidence that may not be sent to a
	// provider (secondary, or matching a secret pattern).
	ContentAvailable bool `json:"content_available"`
}

// GapView is what the curator may read about the gap.
type GapView struct {
	ID            string
	Category      string
	Summary       string
	Observed      string
	Expected      string
	Suggested     *Edit
	KnowledgeRefs []string
}

// BaseView is the pinned release the proposal is made against.
type BaseView struct {
	SHA        string
	TreeDigest string
	Files      map[string]string
}

// ExperienceView is a sanitised experience event summary. It is an observation,
// never evidence. Correction text is not exposed.
type ExperienceView struct {
	ID            string   `json:"id"`
	EventType     string   `json:"event_type"`
	Outcome       string   `json:"outcome,omitempty"`
	TaskKind      string   `json:"task_kind,omitempty"`
	ToolName      string   `json:"tool_name,omitempty"`
	ErrorCode     string   `json:"error_code,omitempty"`
	KnowledgeURIs []string `json:"knowledge_uris,omitempty"`
	HasCorrection bool     `json:"has_correction,omitempty"`
}

// FeedbackView is one feedback observation. It is untrusted text.
type FeedbackView struct {
	ID           string `json:"id"`
	KnowledgeURI string `json:"knowledge_uri"`
	Revision     string `json:"revision"`
	Observation  string `json:"observation"`
	// feedback classification. It says what kind of statement this is and how far
	// it is trusted. It is metadata, never evidence.
	Kind      string `json:"kind,omitempty"`
	Scope     string `json:"scope,omitempty"`
	Authority string `json:"authority,omitempty"`
	Status    string `json:"status,omitempty"`
}

// Backend is the only door from the curator to stored data. Every method is
// scoped by the context identifiers and must refuse anything outside them.
// It has no write method, no credential accessor and no URL fetch.
type Backend interface {
	Gap(ctx context.Context, ic InvestigationContext) (GapView, error)
	Base(ctx context.Context, ic InvestigationContext) (BaseView, error)
	Sources(ctx context.Context, ic InvestigationContext) ([]SourceDescriptor, error)
	Evidence(ctx context.Context, ic InvestigationContext, id string) (Evidence, error)
	Experience(ctx context.Context, ic InvestigationContext, id string) (ExperienceView, error)
	Feedback(ctx context.Context, ic InvestigationContext, id string) (FeedbackView, error)
}

// CompletionRequest is model input. It never carries golden answers, secrets
// or raw traces.
type CompletionRequest struct {
	System    string
	User      string
	MaxTokens int
	// UserBlocks, when set, is User split at boundaries that do not change
	// between calls of one attempt; joined, the blocks equal User. Only the
	// last block changes from call to call, so a provider that supports
	// prompt caching may cache everything before it. A provider may ignore
	// it and send User.
	UserBlocks []string
	// JSONSchema, when set, asks the provider to hold its reply to this JSON
	// schema (Anthropic structured outputs). A provider that cannot ignores
	// it, so the caller still parses the reply strictly.
	JSONSchema map[string]any
}

// CompletionResponse is model output with the provider's token counts.
type CompletionResponse struct {
	Text         string
	InputTokens  int
	OutputTokens int
}

// Completer is the provider interface. A provider cannot choose a tool, a
// host or a credential. It returns text that the curator parses strictly.
type Completer interface {
	Name() string
	Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}

// ModelPolicy is the workspace data policy. Both flags must be set before any
// content leaves the process.
type ModelPolicy struct {
	Enabled           bool
	AllowDataTransfer bool
	// AllowPersonalData sends personal data (policy.FindPII) to the provider
	// as it is. False, the default, masks it byte for byte in every prompt, so
	// offsets still address the stored snapshot and grounding is unchanged.
	AllowPersonalData bool
}

// ProviderError lets an adapter expose an HTTP status without this package
// importing it.
type ProviderError interface {
	error
	ProviderStatus() int
}

// RetryAfter lets an adapter pass on how long the provider asked the caller
// to wait before retrying (an HTTP Retry-After header).
type RetryAfter interface {
	error
	RetryDelay() time.Duration
}

// Sentinel errors.
var (
	ErrDenied         = errors.New("curator tool request denied")
	ErrInvalidArgs    = errors.New("curator tool arguments are invalid")
	ErrNotFound       = errors.New("curator object not found in scope")
	ErrRateLimited    = errors.New("model provider rate limited")
	ErrUnavailable    = errors.New("model provider unavailable")
	ErrReplayMismatch = errors.New("curator replay does not match the ledger")
	// ErrModelRefusal is a reply the model declined to give (stop reason
	// refusal). An adapter returns it; callers test for it here, without
	// importing the adapter.
	ErrModelRefusal = errors.New("model declined the request")
)

func normSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

var caseIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)
