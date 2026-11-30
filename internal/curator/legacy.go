package curator

import (
	"fmt"
	"strings"
)

// AdaptLegacy lifts a pre-KF-28 model proposal into spans-v1 and runs it
// through GroundEdits. The old adapter returned only evidence ids, so a span
// is accepted only where a sentence the edit adds appears verbatim in the
// cited authoritative evidence. Token occurrence and token swaps do not
// authorise anything here.
func AdaptLegacy(req Request, prop Proposal) (ProposalDecision, error) {
	d := ProposalDecision{SchemaVersion: SchemaVersion, Decision: prop.Decision, Method: "legacy-model", Risk: "medium",
		Model: prop.Model, PromptVersion: PromptVersion, Sources: prop.SourceRevisions, TargetPaths: prop.TargetPaths}
	if !d.Actionable() {
		if len(prop.Edits) > 0 {
			return ProposalDecision{}, fmt.Errorf("decision %s must not include edits", prop.Decision)
		}
		return d, nil
	}
	if len(prop.Claims) == 0 {
		return ProposalDecision{}, fmt.Errorf("update has no claim-to-evidence map")
	}
	byID := map[string]Evidence{}
	for _, ev := range req.Evidence {
		byID[ev.ID] = ev
	}
	var added []string
	for _, e := range prop.Edits {
		added = append(added, multisetDiff(splitSentences(e.New), splitSentences(e.Old))...)
	}
	var claims []Claim
	var ids []string
	for i, c := range prop.Claims {
		claim := Claim{ID: fmt.Sprintf("c%d", i+1), Claim: c.Claim, EvidenceIDs: c.EvidenceIDs, Subject: "legacy-model", Predicate: "states", Scope: "workspace"}
		for _, evID := range c.EvidenceIDs {
			ev, ok := byID[evID]
			if !ok {
				return ProposalDecision{}, fmt.Errorf("claim cites unresolved evidence %s", evID)
			}
			for _, sentence := range added {
				if isStructural(sentence) || len(sentence) < 12 {
					continue
				}
				at := strings.Index(ev.Content, strings.TrimRight(sentence, "."))
				if at < 0 {
					continue
				}
				end := at + len(strings.TrimRight(sentence, "."))
				span := EvidenceSpan{SnapshotID: ev.ID, EvidenceID: ev.ID, Digest: ev.Digest, StartByte: at, EndByte: end,
					QuoteSHA256: Sha256Hex([]byte(ev.Content[at:end]))}
				claim.Spans = append(claim.Spans, fillLines(span, ev.Content))
				if claim.Value == "" {
					claim.Value = strings.TrimRight(sentence, ".")
				}
			}
		}
		if len(claim.Spans) == 0 {
			return ProposalDecision{}, fmt.Errorf("claim %d has no sentence found verbatim in its evidence", i+1)
		}
		ids = append(ids, claim.ID)
		claims = append(claims, claim)
	}
	edits := append([]Edit(nil), prop.Edits...)
	for i := range edits {
		edits[i].ClaimIDs = ids
	}
	if v := GroundEdits(GroundEnv{Files: req.Files, Evidence: req.Evidence, StrictDigest: true, Limits: DefaultLimits(), DataAccess: req.DataAccess}, edits, claims); v != nil {
		return ProposalDecision{}, v
	}
	d.Edits, d.Claims = edits, claims
	d.Summary = fmt.Sprintf("Legacy model proposal accepted after verbatim span grounding: %d edit(s).", len(edits))
	return d, nil
}
