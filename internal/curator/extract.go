package curator

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// extract runs the explicitly configured deterministic extractors. They are
// plain data (Rule), never defaults, and their output passes the grounding
// check every proposal passes. It reads every allowed source, so it is charged
// to the source-fetch budget up front under one idempotent key.
func (r *run) extract(ctx context.Context) (ProposalDecision, bool, error) {
	ids := r.ic.AllowedSourceIDs
	d, err := r.reserve(ctx, Reservation{Key: "extract", SourceFetches: len(ids)})
	if err != nil {
		return ProposalDecision{}, false, err
	}
	if d != nil {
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
	var feedback []string
	for _, id := range r.ic.FeedbackIDs {
		if len(feedback) == 5 {
			break
		}
		fb, err := r.sess.Backend.Feedback(ctx, r.ic, id)
		if err != nil {
			return ProposalDecision{}, false, err
		}
		feedback = append(feedback, safeText(fb.Observation, 300))
	}
	g := r.sess.Gap
	req := Request{GapID: g.ID, Category: g.Category, Summary: g.Summary, Observed: g.Observed, Expected: g.Expected,
		Suggested: g.Suggested, Feedback: feedback, Files: r.sess.Base.Files, Evidence: evs, Rules: r.c.Extractors, StrictSuggested: true,
		Now: r.c.now(), DataAccess: r.c.DataAccess, Paths: r.c.Paths}
	prop, err := Propose(ctx, req)
	row := Action{Step: -1, Kind: KindExtract, Name: "rules", InputDigest: DigestOf(g.ID), EvidenceIDs: ids}
	if err != nil {
		row.Outcome, row.Reason = OutcomeRejected, "extractor-error"
		r.recordStop(ctx, row)
		return r.stop(ReasonValidation, "extractor-error"), true, nil
	}
	dec := r.fromProposal(prop, evs)
	if dec.Actionable() {
		if err := Validate(req, dec.Proposal()); err != nil {
			row.Outcome, row.Reason = OutcomeRejected, "extractor-ungrounded"
			r.recordStop(ctx, row)
			return r.stop(ReasonValidation, "extractor-ungrounded"), true, nil
		}
	}
	row.Outcome, row.OutputDigest, row.Reason = OutcomeOK, "sha256:"+dec.Digest(), prop.Decision
	if err := r.record(ctx, row); err != nil {
		return ProposalDecision{}, false, err
	}
	switch prop.Decision {
	case DecisionUpdate, DecisionCreateSkill, DecisionEscalate:
		if prop.Decision == DecisionEscalate {
			dec.AbstainReason = ReasonConflict
		}
		return dec, true, nil
	}
	if dec.AbstainReason == "" {
		dec.AbstainReason = ReasonNoEvidence
		if prop.Decision == DecisionNoChange {
			dec.AbstainReason = ReasonNoChange
		}
		// A data-access abstain names why: a missing tool, policy reference or
		// schema is a reason for a person to supply the descriptor.
		if code, ok := strings.CutPrefix(lastConflict(prop), "data-access: "); ok {
			dec.ReasonDetail = clip(code, 60)
		}
	}
	r.fallback = &dec
	return dec, false, nil
}

func lastConflict(p Proposal) string {
	if len(p.Conflicts) == 0 {
		return ""
	}
	return p.Conflicts[len(p.Conflicts)-1]
}

// fromProposal turns an extractor proposal into a decision. The extractor names
// the evidence it read, not the place in it, so the claims of each edit are
// located here: a claim with a verified span for each thing the edit takes
// from its evidence. What cannot be located is not claimed, and the grounding
// check then refuses the edit.
func (r *run) fromProposal(prop Proposal, evs []Evidence) ProposalDecision {
	d := ProposalDecision{SchemaVersion: SchemaVersion, Decision: prop.Decision, Method: "extractor", Risk: prop.Risk,
		Model: "deterministic", PromptVersion: PromptVersion, Conflicts: prop.Conflicts, Sources: prop.SourceRevisions,
		TargetPaths: prop.TargetPaths, Edits: prop.Edits}
	if d.Risk == "" {
		d.Risk = "low"
	}
	byID := map[string]Evidence{}
	for _, ev := range evs {
		byID[ev.ID] = ev
	}
	if !d.Actionable() {
		d.Summary = "Deterministic extractors proposed no edit: " + prop.Decision
		d.Edits = nil
		return d
	}
	if declaresContracts(prop.Claims) {
		// A data-access proposal already carries verified spans and claim ids.
		// Keep them: they are what the publication gate re-checks.
		d.Claims = append([]Claim(nil), prop.Claims...)
		d.Edits = append([]Edit(nil), prop.Edits...)
		for i, e := range d.Edits {
			op := Operation{Kind: "replace", Path: e.Path, NewDigest: DigestOf(e.New), Bytes: len(e.New), ClaimIDs: e.ClaimIDs, Hunks: 1}
			if e.Old == "" {
				op.Kind, op.Hunks = "create", 0
			}
			if body, ok := r.sess.Base.Files[e.Path]; ok {
				op.OldDigest = DigestOf(body)
			}
			for j, c := range d.Claims {
				for k, span := range c.Spans {
					if snap := r.sess.byID[span.EvidenceID].SnapshotID; snap != "" {
						d.Claims[j].Spans[k].SnapshotID = snap
					}
				}
			}
			d.Operations = append(d.Operations, op)
			d.AffectedURIs = appendUnique(d.AffectedURIs, URIForPath(r.sess.Base.Files, d.Edits[i].Path))
		}
		d.Summary = fmt.Sprintf("Deterministic data-access synthesis proposed %d file change(s) from %d descriptor(s).", len(d.Edits), len(d.Claims))
		return d
	}
	var cited []Evidence
	text := ""
	for _, c := range prop.Claims {
		if text == "" {
			text = c.Claim
		}
		for _, id := range c.EvidenceIDs {
			if ev, ok := byID[id]; ok && Authoritative(ev) && !slices.ContainsFunc(cited, func(have Evidence) bool { return have.ID == id }) {
				cited = append(cited, ev)
			}
		}
	}
	d.Edits = make([]Edit, len(prop.Edits))
	for i, e := range prop.Edits {
		e.ClaimIDs = nil
		for _, c := range r.locateClaims(e, cited) {
			// The extractor's own words open the review; each further claim
			// says only which value or sentence it quotes.
			c.ID, c.Claim, c.Scope = fmt.Sprintf("c%d", len(d.Claims)+1), text, "workspace"
			if len(d.Claims) > 0 {
				c.Claim = "The evidence states: " + c.Value
			}
			c.Subject, c.Predicate = clip(fmt.Sprintf("%s#%s", e.Path, c.ID), 300), "extractor-supported"
			e.ClaimIDs = append(e.ClaimIDs, c.ID)
			d.Claims = append(d.Claims, c)
		}
		d.Edits[i] = e
		op := Operation{Kind: "replace", Path: e.Path, NewDigest: DigestOf(e.New), Bytes: len(e.New), ClaimIDs: e.ClaimIDs, Hunks: 1}
		if e.Old == "" {
			op.Kind, op.Hunks = "create", 0
		} else if body, ok := r.sess.Base.Files[e.Path]; ok {
			op.OldDigest = DigestOf(body)
		}
		d.Operations = append(d.Operations, op)
		d.AffectedURIs = appendUnique(d.AffectedURIs, URIForPath(r.sess.Base.Files, e.Path))
	}
	d.Summary = fmt.Sprintf("Deterministic extractors proposed %d edit(s) from %d claim(s).", len(d.Edits), len(d.Claims))
	return d
}

// locateClaims returns the claims an edit takes from its evidence: one for each
// backtick token it adds, quoted by the source sentences that contain the
// token, and one for each whole source sentence it adds.
func (r *run) locateClaims(e Edit, evs []Evidence) []Claim {
	var claims []Claim
	old := backtickTokens(e.Old)
	for _, tok := range backtickTokens(e.New) {
		if slices.Contains(old, tok) || slices.ContainsFunc(claims, func(c Claim) bool { return c.Value == tok }) {
			continue
		}
		if c := r.claimFrom(evs, tok, func(sentence string) bool { return strings.Contains(sentence, tok) }); len(c.Spans) > 0 {
			claims = append(claims, c)
		}
	}
	for _, added := range multisetDiff(splitSentences(e.New), splitSentences(e.Old)) {
		want := []string{strings.TrimRight(added, ".")}
		// A sentence a token's claim already quotes needs no claim of its own.
		if c := r.claimFrom(evs, clip(want[0], 300), func(sentence string) bool { return quoted(sentence, want) }); len(c.Spans) > 0 &&
			!slices.ContainsFunc(claims, func(have Claim) bool { return slices.Contains(have.Spans, c.Spans[0]) }) {
			claims = append(claims, c)
		}
	}
	return claims
}

// claimFrom quotes the source sentences that match, up to the limit a claim
// may carry.
func (r *run) claimFrom(evs []Evidence, value string, match func(string) bool) Claim {
	c := Claim{Value: value}
	lim := DefaultLimits()
	for _, ev := range evs {
		for _, s := range logicalSentences(ev.Content) {
			if len(c.Spans) == lim.MaxSpansPerClaim || s.end-s.start > lim.MaxQuoteBytes || !match(s.text) {
				continue
			}
			c.Spans = append(c.Spans, fillLines(EvidenceSpan{SnapshotID: r.sess.byID[ev.ID].SnapshotID, EvidenceID: ev.ID, Digest: ev.Digest,
				StartByte: s.start, EndByte: s.end, QuoteSHA256: Sha256Hex([]byte(ev.Content[s.start:s.end]))}, ev.Content))
			c.EvidenceIDs = appendUnique(c.EvidenceIDs, ev.ID)
		}
	}
	return c
}
