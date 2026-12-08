package curator

import (
	"context"
	"fmt"
	"strings"
)

// ProcedureStep is one abstract step of a mined procedure. It names an allowed
// tool and identifiers. It has no argument and no result.
type ProcedureStep struct {
	Index       int    `json:"index"`
	Tool        string `json:"tool"`
	Purpose     string `json:"purpose,omitempty"`
	ParamSchema string `json:"param_schema,omitempty"`
	After       []int  `json:"after"`
}

// ProcedureView is what an investigation may know about the procedure
// candidate behind its gap (KF-30). Counts describe observed correlation. The
// view is an observation, never evidence: it can say which steps were seen, not
// that they are right.
type ProcedureView struct {
	CandidateID     string          `json:"candidate_id"`
	TaskKind        string          `json:"task_kind"`
	Scope           string          `json:"scope"`
	Entities        []string        `json:"entities"`
	Steps           []ProcedureStep `json:"steps"`
	SupportRuns     int             `json:"support_runs"`
	DistinctActors  int             `json:"distinct_actors"`
	Counterexamples int             `json:"counterexamples"`
	Competing       int             `json:"competing_procedures"`
	SuccessLowerPct int             `json:"success_lower_bound_pct"`
	Escalated       bool            `json:"escalated"`
	// ExistingSkillRefs are approved skills that overlap the candidate.
	ExistingSkillRefs []string `json:"existing_skill_refs"`
	Note              string   `json:"note"`
}

// ProcedureReader is the optional Backend extension that returns the view for
// the gap of an investigation. found is false for a gap that is not a
// procedure gap.
type ProcedureReader interface {
	Procedure(ctx context.Context, ic InvestigationContext) (view ProcedureView, found bool, err error)
}

// ProcedureInput is everything deterministic synthesis may read. It holds the
// pinned tree and the allowed source snapshots, and nothing else.
type ProcedureInput struct {
	View     ProcedureView
	Files    map[string]string
	Evidence []Evidence
	BaseSHA  string
	TreeHash string
	// Paths is the proposal path policy.
	Paths PathPolicy
}

// ProcedureOutcome is the result of deterministic synthesis. Exactly one of
// Draft and Abstain is set. The draft is untrusted until BuildDecision accepts
// it, like a draft written by a model.
type ProcedureOutcome struct {
	Draft *Draft
	// Abstain is a stable reason code. Detail is short and holds no source text.
	Abstain string
	Detail  string
	// Decision is the abstaining decision: insufficient-evidence, escalate or
	// no-change.
	Decision string
}

// ProcedureSynth builds a skill draft from a view and authoritative sources. It
// is pure and has no I/O. It never executes anything and never emits a script.
type ProcedureSynth interface {
	Synthesize(in ProcedureInput) ProcedureOutcome
}

// ToolReadProcedure reads the view of the investigation's procedure candidate.
const ToolReadProcedure = "read_procedure"

// ProcedureRegistry is the default registry plus the typed read of the
// procedure view. It goes through the same dispatcher, budget and ledger.
// Like DefaultRegistry it panics only on an invalid static table, which the
// package tests catch.
func ProcedureRegistry() *Registry {
	r := DefaultRegistry()
	if err := r.Register(Tool{Name: ToolReadProcedure, ArgsHelp: `{}`,
		Summary: "read the abstract steps, support and counterexamples of the mined procedure behind this gap. It is an observation, never evidence",
		Decode:  decoder[struct{}](), Run: runReadProcedure}); err != nil {
		panic(err) // unreachable: the name is static and not in DefaultRegistry.
	}
	return r
}

func runReadProcedure(ctx context.Context, s *Session, _ any) (ToolResult, error) {
	rd, ok := s.Backend.(ProcedureReader)
	if !ok {
		return ToolResult{}, ErrNotFound
	}
	view, found, err := rd.Procedure(ctx, s.IC)
	if err != nil {
		return ToolResult{}, err
	}
	if !found {
		return ToolResult{}, ErrNotFound
	}
	return ToolResult{Body: map[string]any{"procedure": view, "kind": "observation-not-evidence"}}, nil
}

// procedure runs deterministic synthesis for a missing-procedure gap that has
// a procedure candidate. It reads each allowed source once under one
// idempotent source-fetch reservation. The draft it returns passes through the
// same BuildDecision and GroundEdits as a model draft. If it abstains the
// investigation continues, so a configured model may still try, and the
// abstention is kept as the fallback.
func (r *run) procedure(ctx context.Context) (ProposalDecision, bool, error) {
	rd, ok := r.sess.Backend.(ProcedureReader)
	if !ok {
		return ProposalDecision{}, false, nil
	}
	view, found, err := rd.Procedure(ctx, r.ic)
	if err != nil {
		return ProposalDecision{}, false, err
	}
	if !found {
		return ProposalDecision{}, false, nil
	}
	ids := r.ic.AllowedSourceIDs
	if d := r.reserve(ctx, Reservation{Key: "procedure", SourceFetches: len(ids)}); d != nil {
		if r.fail != nil {
			return ProposalDecision{}, false, r.fail
		}
		return *d, true, nil
	}
	evs := make([]Evidence, 0, len(ids))
	for _, id := range ids {
		ev, err := r.sess.SourceContent(ctx, id)
		if err != nil {
			return ProposalDecision{}, false, err
		}
		evs = append(evs, ev)
	}
	out := r.c.Procedures.Synthesize(ProcedureInput{View: view, Files: r.sess.Base.Files, Evidence: evs,
		BaseSHA: r.sess.Base.SHA, TreeHash: r.sess.Base.TreeDigest, Paths: r.c.Paths})
	row := Action{Step: -1, Kind: KindExtract, Name: "procedure", InputDigest: DigestOf(view.CandidateID), EvidenceIDs: ids}
	if out.Draft == nil {
		row.Outcome, row.Reason = OutcomeRejected, clip(out.Abstain, 60)
		if err := r.record(ctx, row); err != nil {
			return ProposalDecision{}, false, err
		}
		decision := out.Decision
		if decision == "" {
			decision = DecisionInsufficient
		}
		d := r.none(decision, out.Abstain, "No grounded procedure skill: "+out.Abstain+". A reviewer may document the procedure in an authoritative source.")
		d.Method, d.ReasonDetail = "procedure", clip(out.Detail, 120)
		if decision == DecisionEscalate {
			d.AbstainReason = ReasonConflict
		}
		d.ExperienceIDs = r.ic.ExperienceIDs
		r.fallback = &d
		if decision == DecisionEscalate || decision == DecisionNoChange {
			return d, true, nil
		}
		return d, false, nil
	}
	dec, v := BuildDecision(ctx, BuildEnv{Session: r.sess, Paths: r.c.Paths, Limits: r.lim, Model: "deterministic-procedure"}, *out.Draft)
	if v != nil {
		row.Outcome, row.Reason = OutcomeRejected, v.Code
		if err := r.record(ctx, row); err != nil {
			return ProposalDecision{}, false, err
		}
		return r.stop(ReasonValidation, v.Code), true, nil
	}
	dec.Method, dec.Model = "procedure", "deterministic-procedure"
	dec.Summary = clip(procedureSummary(view, dec), 1200)
	row.Outcome, row.OutputDigest, row.Reason = OutcomeOK, "sha256:"+dec.Digest(), dec.Decision
	if err := r.record(ctx, row); err != nil {
		return ProposalDecision{}, false, err
	}
	return dec, true, nil
}

// procedureSummary is the review text of a synthesised skill: support, scope
// and counterexamples, no trace data.
func procedureSummary(v ProcedureView, d ProposalDecision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d file change(s) for task kind %s (scope %s). Observed in %d distinct verified runs by %d actor(s), %d unresolved counterexample(s), %d competing pattern(s); the lower bound of the observed success share is %d%%. This is correlation, not a cause. ",
		d.Decision, len(d.Edits), v.TaskKind, v.Scope, v.SupportRuns, v.DistinctActors, v.Counterexamples, v.Competing, v.SuccessLowerPct)
	fmt.Fprintf(&b, "%d sentence(s) need reviewer confirmation and are not machine-verified.", len(AckSentences(d.Claims)))
	return b.String()
}
