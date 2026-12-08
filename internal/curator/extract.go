package curator

import (
	"context"
	"fmt"
	"strings"
)

// extract runs the explicitly configured deterministic extractors. They are
// plain data (Rule), never defaults, and their output passes the same
// legacy validator as before. It reads every allowed source, so it is charged
// to the source-fetch budget up front under one idempotent key.
func (r *run) extract(ctx context.Context) (ProposalDecision, bool, error) {
	ids := r.ic.AllowedSourceIDs
	if d := r.reserve(ctx, Reservation{Key: "extract", SourceFetches: len(ids)}); d != nil {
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

// fromProposal lifts a legacy extractor proposal into the structured shape.
// Spans are located by value and recorded for provenance. The persisted
// claim stays in the legacy shape, because the extractor, not a quote, is the
// authority for these edits and the legacy validator already checked them.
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
	ids := make([]string, 0, len(prop.Claims))
	for i, c := range prop.Claims {
		id := fmt.Sprintf("c%d", i+1)
		ids = append(ids, id)
		sc := Claim{Claim: c.Claim, EvidenceIDs: c.EvidenceIDs, ID: id, Subject: clip(strings.Join(prop.TargetPaths, ","), 300),
			Predicate: "extractor-supported", Value: clip(normSpace(c.Claim), 300), Scope: "workspace"}
		for _, evID := range c.EvidenceIDs {
			if ev, ok := byID[evID]; ok {
				if span, ok := provenanceSpan(ev, prop.Edits, r.sess.byID[evID].SnapshotID); ok {
					sc.Spans = append(sc.Spans, span)
				}
			}
		}
		d.Claims = append(d.Claims, sc)
	}
	d.Edits = make([]Edit, len(prop.Edits))
	for i, e := range prop.Edits {
		e.ClaimIDs = ids
		d.Edits[i] = e
		op := Operation{Kind: "replace", Path: e.Path, NewDigest: DigestOf(e.New), Bytes: len(e.New), ClaimIDs: ids, Hunks: 1}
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

// provenanceSpan locates the evidence line that carries a token of the edit.
func provenanceSpan(ev Evidence, edits []Edit, snapshot string) (EvidenceSpan, bool) {
	var tokens []string
	for _, e := range edits {
		tokens = append(tokens, backtickTokens(e.New)...)
	}
	offset := 0
	for _, line := range strings.SplitAfter(ev.Content, "\n") {
		trimmed := strings.TrimRight(line, "\r\n")
		for _, tok := range tokens {
			if len(strings.TrimSpace(trimmed)) >= 12 && strings.Contains(trimmed, tok) {
				span := EvidenceSpan{SnapshotID: snapshot, EvidenceID: ev.ID, Digest: ev.Digest, StartByte: offset,
					EndByte: offset + len(trimmed), QuoteSHA256: Sha256Hex([]byte(trimmed))}
				return fillLines(span, ev.Content), true
			}
		}
		offset += len(line)
	}
	return EvidenceSpan{}, false
}
