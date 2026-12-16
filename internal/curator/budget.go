package curator

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"
)

// Budget bounds one investigation attempt. Zero fields take the default.
// Every field is clamped to a hard maximum, so configuration can lower a
// limit but never lift it past the ceiling.
type Budget struct {
	MaxModelCalls    int           `json:"max_model_calls"`
	MaxSourceFetches int           `json:"max_source_fetches"`
	MaxTokens        int           `json:"max_tokens"`
	MaxToolSteps     int           `json:"max_tool_steps"`
	MaxWall          time.Duration `json:"max_wall"`
	MaxEvidenceBytes int           `json:"max_evidence_bytes"`
	// MaxOutputTokens caps one completion. It is part of the reservation.
	MaxOutputTokens int `json:"max_output_tokens"`
}

// Budget defaults and hard maxima (the agentic curator section 2, recalibrated in ADR 0026).
//
// The defaults are sized so that a typical investigation (list sources, read
// two or three evidence windows, read the target document, propose) finishes
// with room to correct one rejected draft. Every call resends the whole
// transcript and thinking models spend part of the output allowance on
// reasoning, so the earlier 8000-token, four-call default stopped most real
// investigations before they could propose. The hard maxima are the
// backstop; the database enforces the same ceilings.
const (
	DefaultModelCalls    = 10
	DefaultSourceFetches = 20
	DefaultTokens        = 60_000
	DefaultToolSteps     = 24
	DefaultWall          = 5 * time.Minute
	DefaultEvidenceBytes = 128 << 10
	DefaultOutputTokens  = 8000

	HardMaxModelCalls    = 16
	HardMaxSourceFetches = 100
	HardMaxTokens        = 100_000
	HardMaxToolSteps     = 40
	HardMaxWall          = 10 * time.Minute
	HardMaxEvidenceBytes = 256 << 10
	HardMaxOutputTokens  = 8000

	// MinOutputTokens is the smallest completion worth reserving. A call that
	// cannot afford it is not started.
	MinOutputTokens = 128
)

// DefaultBudget returns the documented defaults.
func DefaultBudget() Budget {
	return Budget{}.Normalize()
}

// Normalize applies defaults to zero fields and clamps to the hard maxima.
func (b Budget) Normalize() Budget {
	fill := func(v *int, def, hard int) {
		if *v <= 0 {
			*v = def
		}
		*v = min(*v, hard)
	}
	fill(&b.MaxModelCalls, DefaultModelCalls, HardMaxModelCalls)
	fill(&b.MaxSourceFetches, DefaultSourceFetches, HardMaxSourceFetches)
	fill(&b.MaxTokens, DefaultTokens, HardMaxTokens)
	fill(&b.MaxToolSteps, DefaultToolSteps, HardMaxToolSteps)
	fill(&b.MaxEvidenceBytes, DefaultEvidenceBytes, HardMaxEvidenceBytes)
	fill(&b.MaxOutputTokens, DefaultOutputTokens, HardMaxOutputTokens)
	if b.MaxWall <= 0 {
		b.MaxWall = DefaultWall
	}
	b.MaxWall = min(max(b.MaxWall, time.Second), HardMaxWall)
	// Floors keep a configured value inside what the database accepts and
	// leave room for at least one useful call.
	b.MaxTokens = max(b.MaxTokens, 2*MinOutputTokens)
	b.MaxEvidenceBytes = max(b.MaxEvidenceBytes, 1024)
	b.MaxOutputTokens = max(b.MaxOutputTokens, MinOutputTokens)
	return b
}

// Reason codes for a budget stop. They are stable and low cardinality.
const (
	ExhaustedModelCalls    = "model-calls"
	ExhaustedSourceFetches = "source-fetches"
	ExhaustedTokens        = "tokens"
	ExhaustedToolSteps     = "tool-steps"
	ExhaustedWall          = "wall-time"
	ExhaustedEvidenceBytes = "evidence-bytes"
	ExhaustedOverage       = "token-overage"
)

// BudgetUse is what an attempt consumed. Tokens are conservative: a call that
// failed is charged its input estimate because the provider may still bill it.
type BudgetUse struct {
	ModelCalls    int    `json:"model_calls"`
	SourceFetches int    `json:"source_fetches"`
	ToolSteps     int    `json:"tool_steps"`
	Tokens        int64  `json:"tokens"`
	EvidenceBytes int64  `json:"evidence_bytes"`
	Overage       bool   `json:"token_overage,omitempty"`
	Exhausted     string `json:"exhausted,omitempty"`
}

// BudgetState is the durable budget row.
type BudgetState struct {
	Limits     Budget    `json:"limits"`
	Used       BudgetUse `json:"used"`
	StartedAt  time.Time `json:"started_at"`
	DeadlineAt time.Time `json:"deadline_at"`
}

// Remaining returns the unspent token allowance.
func (s BudgetState) RemainingTokens() int64 {
	return int64(s.Limits.MaxTokens) - s.Used.Tokens
}

// Reservation is taken before the work it pays for. Key makes a retry of the
// same reservation after a crash idempotent. A new call, including a retry of
// a failed one, must use a new key.
type Reservation struct {
	Key           string
	ModelCalls    int
	SourceFetches int
	ToolSteps     int
	Tokens        int64
	EvidenceBytes int64
	Now           time.Time
}

// Settlement reconciles a reserved token count with the provider's count.
type Settlement struct {
	Key        string
	TokenDelta int64
	Overage    bool
}

// ExhaustedError reports which cap stopped the attempt.
type ExhaustedError struct{ Reason string }

func (e *ExhaustedError) Error() string { return "curator budget exhausted: " + e.Reason }

// IsExhausted extracts the reason from an ExhaustedError.
func IsExhausted(err error) (string, bool) {
	if e, ok := errors.AsType[*ExhaustedError](err); ok {
		return e.Reason, true
	}
	return "", false
}

// EstimateTokens is a deliberately pessimistic token estimate. It assumes one
// token per three bytes and one extra token per non-ASCII rune, and adds a
// fixed framing allowance. Real providers usually count fewer tokens, so the
// reservation over-counts and the reconcile step gives the difference back.
func EstimateTokens(s string) int64 {
	n := int64(len(s)/3) + 16
	if len(s) > 0 && utf8.RuneCountInString(s) != len(s) {
		for _, r := range s {
			if r >= utf8.RuneSelf {
				n++
			}
		}
	}
	return n
}

// Action is one immutable ledger row. It holds digests and counts, never a raw
// prompt, a hidden reasoning trace or evidence text.
type Action struct {
	Seq          int      `json:"seq"`
	Step         int      `json:"step"`
	Try          int      `json:"try"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	InputDigest  string   `json:"input_digest"`
	OutputDigest string   `json:"output_digest"`
	EvidenceIDs  []string `json:"evidence_ids,omitempty"`
	DurationMS   int64    `json:"duration_ms"`
	InputTokens  int      `json:"input_tokens"`
	OutputTokens int      `json:"output_tokens"`
	Outcome      string   `json:"outcome"`
	Reason       string   `json:"reason,omitempty"`
	// Payload is the validated, typed model action kept only so a restart can
	// replay a completed step. It lives in an expiring table.
	Payload []byte `json:"-"`
}

// Action kinds and outcomes.
const (
	KindGather   = "gather"
	KindExtract  = "extract"
	KindModel    = "model"
	KindTool     = "tool"
	KindValidate = "validate"
	KindDecide   = "decide"

	OutcomeOK          = "ok"
	OutcomeDenied      = "denied"
	OutcomeInvalid     = "invalid"
	OutcomeRejected    = "rejected"
	OutcomeRateLimited = "rate-limited"
	OutcomeUnavailable = "unavailable"
	OutcomeExhausted   = "budget-exhausted"
	OutcomeOverage     = "token-overage"
)

// Ledger is the durable budget, action and decision store for one attempt.
// Implementations must enforce the caps atomically: Reserve either charges
// every dimension or none.
type Ledger interface {
	// Begin creates the budget row on first use. A later call returns the
	// stored limits and deadline, so a restart cannot reset them.
	Begin(ctx context.Context, ic InvestigationContext, now time.Time) (BudgetState, error)
	Reserve(ctx context.Context, ic InvestigationContext, r Reservation) (BudgetState, error)
	Settle(ctx context.Context, ic InvestigationContext, s Settlement) (BudgetState, error)
	// Append is idempotent on (step, kind, try).
	Append(ctx context.Context, ic InvestigationContext, a Action) error
	Actions(ctx context.Context, ic InvestigationContext) ([]Action, error)
	// Decision returns the final stored decision, so a retried activity
	// returns the same answer.
	Decision(ctx context.Context, ic InvestigationContext) (ProposalDecision, bool, error)
	SaveDecision(ctx context.Context, ic InvestigationContext, d ProposalDecision) error
}
