package curator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Draft is the model's propose_patch argument. It is untrusted input. It is
// decoded strictly and rebuilt into a ProposalDecision only by BuildDecision,
// which verifies every span against stored snapshot bytes.
type Draft struct {
	Decision         string           `json:"decision"`
	BaseSHA          string           `json:"base_sha"`
	BaseTreeDigest   string           `json:"base_tree_digest"`
	Operations       []DraftOp        `json:"operations"`
	Claims           []DraftClaim     `json:"claims"`
	Rationale        string           `json:"rationale"`
	Uncertainty      string           `json:"uncertainty"`
	AffectedURIs     []string         `json:"affected_uris"`
	EvaluationIntent EvaluationIntent `json:"evaluation_intent"`
	ExperienceIDs    []string         `json:"experience_ids"`
	FeedbackIDs      []string         `json:"feedback_ids"`
	Risk             string           `json:"risk"`
	AbstainReason    string           `json:"abstain_reason"`
}

// DraftOp is one create, replace or retire. Replace uses exact hunks. Retire
// names a reason. The server writes the tombstone. The model does not.
type DraftOp struct {
	Op           string      `json:"op"`
	Path         string      `json:"path"`
	OldDigest    string      `json:"old_digest"`
	NewContent   string      `json:"new_content"`
	Hunks        []DraftHunk `json:"hunks"`
	ClaimIDs     []string    `json:"claim_ids"`
	RetireReason string      `json:"retire_reason"`
	SupersededBy string      `json:"superseded_by"`
}

// DraftHunk replaces one exact occurrence of Old.
type DraftHunk struct {
	Old string `json:"old"`
	New string `json:"new"`
}

// DraftClaim is one normative statement with its evidence.
type DraftClaim struct {
	ID            string      `json:"id"`
	Subject       string      `json:"subject"`
	Predicate     string      `json:"predicate"`
	Value         string      `json:"value"`
	Scope         string      `json:"scope"`
	EvidenceSpans []DraftSpan `json:"evidence_spans"`
	Acknowledge   []string    `json:"acknowledge"`
}

// DraftSpan names a span by snapshot, digest and quote. Byte offsets are
// optional. Without them the quote must occur exactly once.
type DraftSpan struct {
	SnapshotID string `json:"snapshot_id"`
	Digest     string `json:"digest"`
	StartByte  int    `json:"start_byte"`
	EndByte    int    `json:"end_byte"`
	Quote      string `json:"quote"`
}

// BuildEnv is what BuildDecision may consult.
type BuildEnv struct {
	Session *Session
	Paths   PathPolicy
	Limits  Limits
	Model   string
	// DataAccess configures contract validation (KF-32). Nil is the default.
	DataAccess *DataAccessGate
	// Clock stamps a retire decision. Nil uses the current UTC time.
	Clock func() time.Time
}

var draftDecisions = map[string]bool{DecisionUpdate: true, DecisionCreateSkill: true, DecisionRetire: true, DecisionNoChange: true,
	DecisionInsufficient: true, DecisionEscalate: true}

// BuildDecision turns an untrusted draft into a grounded decision, or reports
// the first violation. Nothing the model wrote is copied into the result
// without passing GroundEdits.
func BuildDecision(ctx context.Context, env BuildEnv, d Draft) (ProposalDecision, *Violation) {
	lim := env.Limits
	if lim.MaxEdits == 0 {
		lim = DefaultLimits()
	}
	s := env.Session
	if !draftDecisions[d.Decision] {
		return ProposalDecision{}, violate("unknown-decision", "decision is not in the allowed set")
	}
	if v := scanDraftText(d); v != nil {
		return ProposalDecision{}, v
	}
	out := ProposalDecision{SchemaVersion: SchemaVersion, Decision: d.Decision, Method: "model", Model: env.Model,
		PromptVersion: PromptVersion, BaseSHA: s.Base.SHA, BaseTreeDigest: s.Base.TreeDigest, Risk: "medium",
		Rationale: clip(strings.TrimSpace(d.Rationale), 400), Uncertainty: clip(strings.TrimSpace(d.Uncertainty), 300)}
	if d.BaseSHA != s.Base.SHA || d.BaseTreeDigest != s.Base.TreeDigest {
		return ProposalDecision{}, violate(CodeStaleBase, "proposal base does not match the pinned release")
	}
	for _, id := range d.ExperienceIDs {
		if !s.exp[id] {
			return ProposalDecision{}, violate("scope-violation", "experience id is not linked to this gap")
		}
	}
	for _, id := range d.FeedbackIDs {
		if !s.fb[id] {
			return ProposalDecision{}, violate("scope-violation", "feedback id is not linked to this attempt")
		}
	}
	out.ExperienceIDs, out.FeedbackIDs = d.ExperienceIDs, d.FeedbackIDs
	out.EvaluationIntent = boundIntent(d.EvaluationIntent)
	if d.Decision == DecisionRetire {
		return buildRetireDecision(env, d, out)
	}
	if d.Decision != DecisionUpdate && d.Decision != DecisionCreateSkill {
		if len(d.Operations) > 0 || len(d.Claims) > 0 {
			return ProposalDecision{}, violate("unexpected-edits", "a decision without edits carries operations or claims")
		}
		out.AbstainReason = ReasonModelAbstained
		out.ReasonDetail = clip(strings.TrimSpace(d.AbstainReason), 60)
		out.Summary = "The model found no grounded edit: " + d.Decision
		return out, nil
	}
	if len(d.Operations) == 0 || len(d.Operations) > lim.MaxEdits {
		return ProposalDecision{}, violate("operation-count", "operation count must be between 1 and %d", lim.MaxEdits)
	}
	claims, err := buildClaims(ctx, s, d.Claims, lim)
	if err != nil {
		return ProposalDecision{}, err
	}
	var edits []Edit
	var ops []Operation
	for _, op := range d.Operations {
		if v := env.Paths.CheckPath(op.Path); v != nil {
			return ProposalDecision{}, v
		}
		built, summary, v := buildOperation(s, op)
		if v != nil {
			return ProposalDecision{}, v
		}
		edits = append(edits, built...)
		ops = append(ops, summary)
	}
	if d.Decision == DecisionCreateSkill {
		if v := checkSkillOps(edits, s.Base.Files); v != nil {
			return ProposalDecision{}, v
		}
	}
	if v := GroundEdits(GroundEnv{Files: s.Base.Files, Evidence: sessionEvidence(s), Paths: env.Paths, Limits: lim, StrictDigest: true, DataAccess: env.DataAccess}, edits, claims); v != nil {
		return ProposalDecision{}, v
	}
	out.Edits, out.Claims, out.Operations = edits, claims, ops
	for _, e := range edits {
		out.TargetPaths = appendUnique(out.TargetPaths, e.Path)
		out.AffectedURIs = appendUnique(out.AffectedURIs, URIForPath(s.Base.Files, e.Path))
	}
	for _, c := range claims {
		for _, span := range c.Spans {
			ev := s.evidence[span.EvidenceID]
			out.Sources = appendSource(out.Sources, Source{Location: ev.Location, Revision: ev.Revision, Digest: ev.Digest})
		}
	}
	if len(AckSentences(claims)) > 0 {
		out.Risk = "medium"
	}
	if d.Risk == "high" {
		out.Risk = "high"
	}
	out.Summary = fmt.Sprintf("%s: %d file change(s) from %d claim(s) over %d source(s). %d sentence(s) need reviewer confirmation and are not machine-verified.",
		d.Decision, len(edits), len(claims), len(out.Sources), len(AckSentences(claims)))
	return out, nil
}

func scanDraftText(d Draft) *Violation {
	var b strings.Builder
	add := func(parts ...string) {
		for _, p := range parts {
			b.WriteString(p)
			b.WriteByte('\n')
		}
	}
	add(d.Rationale, d.Uncertainty, d.AbstainReason)
	add(d.AffectedURIs...)
	add(d.EvaluationIntent.Queries...)
	for _, op := range d.Operations {
		add(op.Path, op.NewContent, op.RetireReason, op.SupersededBy)
		for _, h := range op.Hunks {
			add(h.Old, h.New)
		}
	}
	for _, c := range d.Claims {
		add(c.Subject, c.Predicate, c.Value)
		add(c.Acknowledge...)
		for _, sp := range c.EvidenceSpans {
			add(sp.Quote)
		}
	}
	if len(policy.ScanSecrets("draft", b.String())) > 0 {
		return violate(CodeSecret, "draft text matches a secret pattern")
	}
	if policy.InstructionLike(d.Rationale + "\n" + d.Uncertainty) {
		return violate(CodeInjection, "rationale contains instruction-like content")
	}
	return nil
}

func boundIntent(in EvaluationIntent) EvaluationIntent {
	var out EvaluationIntent
	for _, q := range in.Queries {
		if q = strings.TrimSpace(q); q != "" && len(out.Queries) < 5 {
			out.Queries = append(out.Queries, clip(policy.Redact(q), 200))
		}
	}
	for _, id := range in.CaseIDs {
		if id = strings.TrimSpace(id); id != "" && len(out.CaseIDs) < 10 && caseIDRE.MatchString(id) {
			out.CaseIDs = append(out.CaseIDs, id)
		}
	}
	return out
}

func appendUnique(list []string, v string) []string {
	for _, have := range list {
		if have == v {
			return list
		}
	}
	return append(list, v)
}

func appendSource(list []Source, v Source) []Source {
	for _, have := range list {
		if have == v {
			return list
		}
	}
	return append(list, v)
}

func sessionEvidence(s *Session) []Evidence {
	out := make([]Evidence, 0, len(s.evidence))
	for _, ev := range s.evidence {
		out = append(out, ev)
	}
	return out
}

func buildClaims(ctx context.Context, s *Session, in []DraftClaim, lim Limits) ([]Claim, *Violation) {
	if len(in) == 0 || len(in) > lim.MaxClaims {
		return nil, violate("no-claims", "claim count must be between 1 and %d", lim.MaxClaims)
	}
	out := make([]Claim, 0, len(in))
	for _, dc := range in {
		claim := Claim{ID: strings.TrimSpace(dc.ID), Subject: strings.TrimSpace(dc.Subject), Predicate: strings.TrimSpace(dc.Predicate),
			Value: strings.TrimSpace(dc.Value), Scope: strings.TrimSpace(dc.Scope), Ack: dc.Acknowledge}
		if claim.Scope == "" {
			claim.Scope = "workspace"
		}
		if len(dc.EvidenceSpans) == 0 || len(dc.EvidenceSpans) > lim.MaxSpansPerClaim {
			return nil, violate(CodeSpanUnresolved, "claim %s needs between 1 and %d spans", claim.ID, lim.MaxSpansPerClaim)
		}
		for _, ds := range dc.EvidenceSpans {
			id, ok := s.resolveSource(ds.SnapshotID)
			if !ok {
				return nil, violate(CodeSpanUnresolved, "claim %s cites an unknown or out-of-scope source", claim.ID)
			}
			ev, err := s.SourceContent(ctx, id)
			if err != nil {
				return nil, violate(CodeSpanUnresolved, "claim %s cites a source that cannot be read", claim.ID)
			}
			span, v := locateSpan(ds, ev, lim)
			if v != nil {
				return nil, v
			}
			span.EvidenceID = ev.ID
			claim.Spans = append(claim.Spans, span)
			claim.EvidenceIDs = appendUnique(claim.EvidenceIDs, ev.ID)
		}
		claim.Claim = clip(normSpace(claim.Subject+" "+claim.Predicate+" "+claim.Value), 300)
		out = append(out, claim)
	}
	return out, nil
}

// locateSpan converts a draft span into a verified-shape span. The quote must
// match the snapshot bytes at the stated offsets, or occur exactly once when
// no offsets are given. The quote hash is computed here from the stored bytes.
func locateSpan(ds DraftSpan, ev Evidence, lim Limits) (EvidenceSpan, *Violation) {
	if ds.Quote == "" || len(ds.Quote) > lim.MaxQuoteBytes {
		return EvidenceSpan{}, violate(CodeSpanQuote, "span needs a quote of at most %d bytes", lim.MaxQuoteBytes)
	}
	start, end := ds.StartByte, ds.EndByte
	if start == 0 && end == 0 {
		switch strings.Count(ev.Content, ds.Quote) {
		case 0:
			return EvidenceSpan{}, violate(CodeSpanQuote, "quote does not occur in the snapshot")
		case 1:
			start = strings.Index(ev.Content, ds.Quote)
			end = start + len(ds.Quote)
		default:
			return EvidenceSpan{}, violate(CodeSpanAmbiguous, "quote occurs more than once, give byte offsets")
		}
	}
	if start < 0 || end <= start || end > len(ev.Content) {
		return EvidenceSpan{}, violate(CodeSpanRange, "byte range is outside the snapshot")
	}
	if ev.Content[start:end] != ds.Quote {
		return EvidenceSpan{}, violate(CodeSpanQuote, "quote does not match the snapshot bytes at that range")
	}
	span := EvidenceSpan{SnapshotID: ds.SnapshotID, Digest: ds.Digest, StartByte: start, EndByte: end, QuoteSHA256: Sha256Hex([]byte(ds.Quote))}
	return fillLines(span, ev.Content), nil
}

func buildOperation(s *Session, op DraftOp) ([]Edit, Operation, *Violation) {
	summary := Operation{Kind: op.Op, Path: op.Path, ClaimIDs: op.ClaimIDs}
	switch op.Op {
	case "create":
		if len(op.Hunks) > 0 || op.NewContent == "" {
			return nil, summary, violate("operation-shape", "create needs new_content and no hunks")
		}
		summary.NewDigest, summary.Bytes = DigestOf(op.NewContent), len(op.NewContent)
		return []Edit{{Path: op.Path, New: op.NewContent, ClaimIDs: op.ClaimIDs}}, summary, nil
	case "replace":
		body, ok := s.Base.Files[op.Path]
		if !ok {
			return nil, summary, violate("path-missing", "replace targets a file that is not in the pinned tree")
		}
		summary.OldDigest = DigestOf(body)
		if op.OldDigest != summary.OldDigest {
			return nil, summary, violate("old-digest-mismatch", "old_digest does not match the pinned file")
		}
		if (len(op.Hunks) == 0) == (op.NewContent == "") {
			return nil, summary, violate("operation-shape", "replace needs either hunks or new_content")
		}
		if op.NewContent != "" {
			summary.NewDigest, summary.Bytes = DigestOf(op.NewContent), len(op.NewContent)
			return []Edit{{Path: op.Path, Old: body, New: op.NewContent, ClaimIDs: op.ClaimIDs}}, summary, nil
		}
		if len(op.Hunks) > 8 {
			return nil, summary, violate("size-limit", "a replace has more than 8 hunks")
		}
		edits := make([]Edit, 0, len(op.Hunks))
		for _, h := range op.Hunks {
			if h.Old == "" {
				return nil, summary, violate("operation-shape", "a hunk needs old text")
			}
			edits = append(edits, Edit{Path: op.Path, Old: h.Old, New: h.New, ClaimIDs: op.ClaimIDs})
			summary.Bytes += len(h.New)
		}
		summary.Hunks = len(edits)
		return edits, summary, nil
	case "delete":
		return nil, summary, violate("delete-unsupported", "deleting files is not supported; retire leaves a tombstone")
	default:
		return nil, summary, violate("operation-shape", "operation must be create or replace")
	}
}

// checkSkillOps requires create-skill to add a new Agent Skill and nothing
// executable. Edits to existing files use update.
func checkSkillOps(edits []Edit, files map[string]string) *Violation {
	hasSkill := false
	for _, e := range edits {
		if e.Old != "" {
			return violate("operation-shape", "create-skill only creates files")
		}
		if !strings.HasPrefix(e.Path, "skills/") {
			return violate("operation-shape", "create-skill paths must be under skills/")
		}
		if strings.HasSuffix(e.Path, "/SKILL.md") {
			hasSkill = true
		}
	}
	if !hasSkill {
		return violate("operation-shape", "create-skill needs a SKILL.md")
	}
	return nil
}

func buildRetireDecision(env BuildEnv, d Draft, base ProposalDecision) (ProposalDecision, *Violation) {
	if env.Session == nil {
		return ProposalDecision{}, violate("retire-shape", "retire has no pinned tree")
	}
	if len(d.Operations) != 1 || d.Operations[0].Op != "retire" {
		return ProposalDecision{}, violate("operation-shape", "retire needs exactly one retire operation")
	}
	op := d.Operations[0]
	if v := env.Paths.CheckPath(op.Path); v != nil {
		return ProposalDecision{}, v
	}
	query := ""
	if len(base.EvaluationIntent.Queries) > 0 {
		query = base.EvaluationIntent.Queries[0]
	}
	now := time.Now
	if env.Clock != nil {
		now = env.Clock
	}
	built, v := BuildRetire(env.Session.Base.Files, RetireSpec{
		Path: op.Path, Reason: op.RetireReason, SupersededBy: op.SupersededBy,
		LastVerified: now().UTC(), Query: query,
	})
	if v != nil {
		return ProposalDecision{}, v
	}
	built.Method = "model"
	built.Model = base.Model
	built.PromptVersion = base.PromptVersion
	built.BaseSHA = base.BaseSHA
	built.BaseTreeDigest = base.BaseTreeDigest
	built.Rationale = base.Rationale
	built.Uncertainty = base.Uncertainty
	built.ExperienceIDs = base.ExperienceIDs
	built.FeedbackIDs = base.FeedbackIDs
	built.EvaluationIntent = base.EvaluationIntent
	if base.Risk == "high" || d.Risk == "high" {
		built.Risk = "high"
	}
	return built, nil
}
