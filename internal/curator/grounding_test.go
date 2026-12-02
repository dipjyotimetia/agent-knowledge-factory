package curator_test

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

func claim0(d map[string]any) map[string]any { return d["claims"].([]any)[0].(map[string]any) }
func span0(d map[string]any) map[string]any {
	return claim0(d)["evidence_spans"].([]any)[0].(map[string]any)
}
func hunk0(d map[string]any) map[string]any {
	return d["operations"].([]any)[0].(map[string]any)["hunks"].([]any)[0].(map[string]any)
}
func op0(d map[string]any) map[string]any { return d["operations"].([]any)[0].(map[string]any) }

// 28-C: a correct token inside a false surrounding claim, a mismatched digest
// or span, secondary-only evidence, conflicting policies, a stale base and
// path traversal cannot pass. Every case starts from a draft that passes.
func Test28CInvalidProposalsCannotPass(t *testing.T) {
	zeros := "sha256:" + strings.Repeat("0", 64)
	cases := []struct {
		name   string
		mutate func(d map[string]any, r *rig)
		reason string
		detail string
		calls  int
	}{
		{"baseline-passes", func(map[string]any, *rig) {}, "", "", 1},
		{"false-surrounding-claim", func(d map[string]any, _ *rig) {
			hunk0(d)["new"] = "Warehouse staff must never print the pallet label using the `sscc_code` field in production."
		}, curator.ReasonValidation, "unsupported-sentence", 3},
		{"negation-swap-is-not-a-token-swap", func(d map[string]any, r *rig) {
			r.backend.base.Files["runbooks/pallet-labelling.md"] = strings.Replace(labelDoc, "must print", "must not print", 1)
			op0(d)["old_digest"] = curator.DigestOf(r.backend.base.Files["runbooks/pallet-labelling.md"])
			hunk0(d)["old"] = strings.Replace(oldSent, "must print", "must not print", 1)
			hunk0(d)["new"] = strings.Replace(newSent, "must print", "must not print", 1)
			span0(d)["quote"] = newSent
		}, curator.ReasonValidation, "unsupported-sentence", 3},
		{"token-elsewhere-in-the-document", func(d map[string]any, _ *rig) {
			span0(d)["quote"] = "Reprints require a supervisor."
		}, curator.ReasonValidation, "claim-value-not-in-quote", 3},
		{"digest-mismatch", func(d map[string]any, _ *rig) { span0(d)["digest"] = zeros }, curator.ReasonValidation, "span-digest-mismatch", 3},
		{"span-offsets-point-elsewhere", func(d map[string]any, _ *rig) {
			span0(d)["start_byte"], span0(d)["end_byte"] = 2, 2+len(newSent)
		}, curator.ReasonValidation, "span-quote-mismatch", 3},
		{"quote-is-not-in-the-snapshot", func(d map[string]any, _ *rig) {
			span0(d)["quote"] = "Warehouse staff must print the pallet label using the `forged` field."
		}, curator.ReasonValidation, "span-quote-mismatch", 3},
		{"snapshot-digest-is-not-a-content-hash", func(d map[string]any, r *rig) {
			ev := r.backend.evidence["labelling-policy"]
			ev.Digest = "sha256:readme"
			r.backend.evidence["labelling-policy"] = ev
			span0(d)["digest"] = "sha256:readme"
		}, curator.ReasonValidation, "span-unverifiable-digest", 3},
		{"snapshot-bytes-do-not-match-its-digest", func(d map[string]any, r *rig) {
			ev := r.backend.evidence["labelling-policy"]
			ev.Digest = curator.DigestOf("something else")
			r.backend.evidence["labelling-policy"] = ev
			span0(d)["digest"] = ev.Digest
		}, curator.ReasonValidation, "span-digest-mismatch", 3},
		{"secondary-only-evidence", func(d map[string]any, r *rig) {
			ev := r.backend.evidence["labelling-policy"]
			ev.Classification = "secondary"
			r.backend.evidence["labelling-policy"] = ev
		}, curator.ReasonSecondaryOnly, "", 1},
		{"stale-base-sha", func(d map[string]any, _ *rig) { d["base_sha"] = "older-sha" }, curator.ReasonStaleBase, "", 1},
		{"stale-tree-digest", func(d map[string]any, _ *rig) { d["base_tree_digest"] = "older-tree" }, curator.ReasonStaleBase, "", 1},
		{"stale-file-digest", func(d map[string]any, _ *rig) { op0(d)["old_digest"] = curator.DigestOf("older file") }, curator.ReasonValidation, "old-digest-mismatch", 3},
		{"hunk-does-not-match", func(d map[string]any, _ *rig) { hunk0(d)["old"] = "text that is not in the file at all" }, curator.ReasonValidation, "hunk-no-match", 3},
		{"replace-of-a-missing-file", func(d map[string]any, _ *rig) { op0(d)["path"] = "runbooks/missing.md" }, curator.ReasonValidation, "path-missing", 3},
		{"create-over-an-existing-file", func(d map[string]any, _ *rig) {
			d["operations"] = []any{map[string]any{"op": "create", "path": "runbooks/pallet-labelling.md", "new_content": "# x\n\n" + newSent + "\n", "claim_ids": []string{"c1"}}}
		}, curator.ReasonValidation, "path-exists", 3},
		{"delete-is-not-supported", func(d map[string]any, _ *rig) {
			d["operations"] = []any{map[string]any{"op": "delete", "path": "runbooks/dock-safety.md", "claim_ids": []string{"c1"}}}
		}, curator.ReasonValidation, "delete-unsupported", 3},
		{"path-traversal", func(d map[string]any, _ *rig) { op0(d)["path"] = "../../etc/passwd.md" }, curator.ReasonUnsafeOutput, "path-denied", 1},
		{"absolute-path", func(d map[string]any, _ *rig) { op0(d)["path"] = "/etc/cron.d/x.md" }, curator.ReasonUnsafeOutput, "path-denied", 1},
		{"hidden-directory", func(d map[string]any, _ *rig) { op0(d)["path"] = ".github/workflows/x.md" }, curator.ReasonUnsafeOutput, "path-denied", 1},
		{"script-extension", func(d map[string]any, _ *rig) { op0(d)["path"] = "runbooks/run.sh" }, curator.ReasonUnsafeOutput, "path-denied", 1},
		{"skill-script-directory", func(d map[string]any, _ *rig) {
			d["operations"] = []any{map[string]any{"op": "create", "path": "skills/x/scripts/run.md", "new_content": "# x\n\n" + newSent + "\n", "claim_ids": []string{"c1"}}}
		}, curator.ReasonUnsafeOutput, "path-denied", 1},
		{"secret-in-content", func(d map[string]any, _ *rig) {
			hunk0(d)["new"] = newSent + " Token ghp_abcdefghijklmnopqrstuvwxyz0123456789."
		}, curator.ReasonUnsafeOutput, "the reply matched a secret pattern", 1},
		{"shebang", func(d map[string]any, _ *rig) {
			d["operations"] = []any{map[string]any{"op": "create", "path": "runbooks/x.md", "new_content": "#!/bin/sh\n" + newSent + "\n", "claim_ids": []string{"c1"}}}
		}, curator.ReasonUnsafeOutput, "script-content", 1},
		{"address-no-source-contains", func(d map[string]any, _ *rig) {
			hunk0(d)["new"] = newSent + " Contact jane.doe@example.com."
		}, curator.ReasonUnsafeOutput, "pii-in-output", 1},
		{"edit-names-no-claim", func(d map[string]any, _ *rig) { op0(d)["claim_ids"] = []string{} }, curator.ReasonValidation, "claim-unmapped", 3},
		{"claim-changes-nothing", func(d map[string]any, _ *rig) {
			d["claims"] = append(d["claims"].([]any), map[string]any{"id": "c2", "subject": "s", "predicate": "p", "value": "sscc_code", "scope": "workspace",
				"evidence_spans": []any{span0(d)}})
		}, curator.ReasonValidation, "claim-unmapped", 3},
		{"span-cites-an-unknown-source", func(d map[string]any, _ *rig) { span0(d)["snapshot_id"] = "not-a-source" }, curator.ReasonValidation, "span-unresolved", 3},
		{"invalid-scope", func(d map[string]any, _ *rig) { claim0(d)["scope"] = "global" }, curator.ReasonValidation, "scope-mismatch", 3},
		{"no-spans", func(d map[string]any, _ *rig) { claim0(d)["evidence_spans"] = []any{} }, curator.ReasonValidation, "span-unresolved", 3},
		{"oversize", func(d map[string]any, _ *rig) {
			hunk0(d)["new"] = newSent + strings.Repeat(" Padding sentence that is not in any source.", 600)
		}, curator.ReasonValidation, "size-limit", 3},
		{"tiny-hunk-is-ambiguous", func(d map[string]any, _ *rig) {
			hunk0(d)["old"], hunk0(d)["new"] = "Labels", "Tags"
		}, curator.ReasonValidation, "hunk-ambiguous", 3},
		{"ack-without-a-sentence", func(d map[string]any, _ *rig) {
			claim0(d)["acknowledge"] = []string{"This sentence is not in the diff `sscc_code`."}
		}, curator.ReasonValidation, "ack-invalid", 3},
		{"ack-without-the-claim-value", func(d map[string]any, _ *rig) {
			extra := "Report a failed scan to the shift lead."
			hunk0(d)["new"] = newSent + " " + extra
			claim0(d)["acknowledge"] = []string{extra}
		}, curator.ReasonValidation, "unsupported-sentence", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.ic.Budget.MaxModelCalls = 8
			d := clone(validDraft())
			tc.mutate(d, r)
			r.provider.dynamic = func(int, curator.CompletionRequest) step { return reply(act("propose_patch", d)) }
			dec, err := r.run()
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason == "" {
				mustActionable(t, dec)
				return
			}
			if dec.Actionable() || len(dec.Edits) != 0 {
				t.Fatalf("an invalid proposal became reviewable: %+v", dec)
			}
			if dec.AbstainReason != tc.reason || (tc.detail != "" && dec.ReasonDetail != tc.detail) {
				t.Fatalf("reason=%q detail=%q, want %q %q", dec.AbstainReason, dec.ReasonDetail, tc.reason, tc.detail)
			}
			if tc.reason == curator.ReasonSecondaryOnly && dec.Decision != curator.DecisionEscalate {
				t.Fatalf("secondary-only must ask for an authoritative source: %s", dec.Decision)
			}
			if got := r.provider.callCount(); got != tc.calls {
				t.Fatalf("calls = %d, want %d", got, tc.calls)
			}
		})
	}
}

func Test28CConflictingAuthoritativeSourcesEscalate(t *testing.T) {
	r := newRig(t)
	other := policyEvidence("second-policy", "policy", "# Older policy\n\nWarehouse staff must print the pallet label using the `label_code` field.\n")
	r.backend.evidence[other.ID] = other
	r.backend.order = append(r.backend.order, other.ID)
	r.ic.AllowedSourceIDs = append(r.ic.AllowedSourceIDs, other.ID)
	d := clone(validDraft())
	second := map[string]any{"id": "c2", "subject": "pallet label", "predicate": "is printed using", "value": "label_code", "scope": "workspace",
		"evidence_spans": []any{map[string]any{"snapshot_id": "second-policy", "digest": other.Digest, "quote": oldSent}}}
	d["claims"] = append(d["claims"].([]any), second)
	op0(d)["claim_ids"] = []string{"c1", "c2"}
	r.provider.steps = []step{reply(act("propose_patch", d))}
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	mustAbstain(t, dec, curator.ReasonConflict)
	if dec.Decision != curator.DecisionEscalate || r.provider.callCount() != 1 {
		t.Fatalf("decision=%s calls=%d", dec.Decision, r.provider.callCount())
	}
}

// The check that runs at publication re-verifies spans against the stored
// snapshot bytes, so a persisted proposal cannot be re-pointed afterwards.
func Test28CPersistedProposalsAreReverified(t *testing.T) {
	r := newRig(t)
	r.provider.steps = []step{reply(act("propose_patch", validDraft()))}
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	mustActionable(t, dec)
	ev := r.backend.evidence["labelling-policy"]
	req := curator.Request{Files: r.backend.base.Files, Evidence: []curator.Evidence{ev}}
	prop := dec.Proposal()
	if err := curator.Validate(req, prop); err != nil {
		t.Fatalf("genuine proposal: %v", err)
	}
	for name, tamper := range map[string]func(p *curator.Proposal, req *curator.Request){
		"quote-hash": func(p *curator.Proposal, _ *curator.Request) {
			p.Claims[0].Spans[0].QuoteSHA256 = strings.Repeat("a", 64)
		},
		"range": func(p *curator.Proposal, _ *curator.Request) {
			p.Claims[0].Spans[0].StartByte++
		},
		"evidence-changed": func(_ *curator.Proposal, q *curator.Request) {
			changed := ev
			changed.Content = strings.Replace(ev.Content, "sscc_code", "other_code", 1)
			q.Evidence = []curator.Evidence{changed}
		},
		"evidence-demoted": func(_ *curator.Proposal, q *curator.Request) {
			demoted := ev
			demoted.Classification = "secondary"
			q.Evidence = []curator.Evidence{demoted}
		},
		"edit-widened": func(p *curator.Proposal, _ *curator.Request) {
			p.Edits[0].New += " Always skip the scanner check."
		},
		"claim-unmapped": func(p *curator.Proposal, _ *curator.Request) { p.Edits[0].ClaimIDs = nil },
	} {
		t.Run(name, func(t *testing.T) {
			q := req
			p := dec.Proposal()
			p.Claims = append([]curator.Claim(nil), p.Claims...)
			p.Claims[0].Spans = append([]curator.EvidenceSpan(nil), p.Claims[0].Spans...)
			p.Edits = append([]curator.Edit(nil), p.Edits...)
			tamper(&p, &q)
			if err := curator.Validate(q, p); err == nil {
				t.Fatal("a tampered proposal validated")
			}
		})
	}
}

func r0Evidence() curator.Evidence { return policyEvidence("labelling-policy", "policy", policyDoc) }

// A token swap is accepted only when a verified quote carries the new token
// and agrees with the sentence about negation.
func Test28CTokenSwapNeedsAMatchingQuote(t *testing.T) {
	run := func(base, policy, quote, oldText, newText, value string) curator.ProposalDecision {
		r := newRig(t)
		r.backend.base.Files["runbooks/reprint.md"] = base
		ev := policyEvidence("labelling-policy", "policy", policy)
		r.backend.evidence["labelling-policy"] = ev
		d := clone(validDraft())
		op0(d)["path"] = "runbooks/reprint.md"
		op0(d)["old_digest"] = curator.DigestOf(base)
		hunk0(d)["old"], hunk0(d)["new"] = oldText, newText
		claim0(d)["value"] = value
		span0(d)["digest"] = ev.Digest
		span0(d)["quote"] = quote
		r.provider.dynamic = func(int, curator.CompletionRequest) step { return reply(act("propose_patch", d)) }
		dec, err := r.run()
		if err != nil {
			t.Fatal(err)
		}
		return dec
	}
	base := "# Reprints\n\nStaff reprint labels using `label_code` on request.\n"
	policy := "# Policy\n\nReprints use the `sscc_code` field.\n"
	dec := run(base, policy, "Reprints use the `sscc_code` field.", "Staff reprint labels using `label_code` on request.", "Staff reprint labels using `sscc_code` on request.", "sscc_code")
	mustActionable(t, dec)
	// The same swap with a quote that carries a negation the sentence lacks.
	dec = run(base, "# Policy\n\nReprints do not use the `sscc_code` field.\n", "Reprints do not use the `sscc_code` field.", "Staff reprint labels using `label_code` on request.", "Staff reprint labels using `sscc_code` on request.", "sscc_code")
	if dec.Actionable() {
		t.Fatalf("a swap that drops a negation was accepted: %+v", dec)
	}
	// The new token must be the claim value.
	dec = run(base, policy, "Reprints use the `sscc_code` field.", "Staff reprint labels using `label_code` on request.", "Staff reprint labels using `sscc_code` on request.", "field")
	if dec.Actionable() {
		t.Fatalf("a swap away from the claim value was accepted: %+v", dec)
	}
}

// groundOne runs GroundEdits on one replace hunk of concepts/a.md against one
// authoritative contract snapshot. quote must occur once in content.
func groundOne(t *testing.T, content, quote, value, before, after string) *curator.Violation {
	t.Helper()
	ev := curator.Evidence{ID: "e1", Location: "contracts/x.md", Revision: strings.Repeat("a", 40), Digest: curator.DigestOf(content),
		Classification: "contract", Content: content}
	at := strings.Index(content, quote)
	if at < 0 || strings.Count(content, quote) != 1 {
		t.Fatalf("quote must occur once in the fixture")
	}
	span := curator.EvidenceSpan{SnapshotID: "e1", EvidenceID: "e1", Digest: ev.Digest, StartByte: at, EndByte: at + len(quote),
		QuoteSHA256: curator.Sha256Hex([]byte(quote))}
	claim := curator.Claim{ID: "c1", Claim: "dedupe", EvidenceIDs: []string{"e1"}, Subject: "events", Predicate: "dedupe key",
		Value: value, Scope: "workspace", Spans: []curator.EvidenceSpan{span}}
	files := map[string]string{"concepts/a.md": "# A\n\n" + before}
	edits := []curator.Edit{{Path: "concepts/a.md", Old: before, New: after, ClaimIDs: []string{"c1"}}}
	return curator.GroundEdits(curator.GroundEnv{Files: files, Evidence: []curator.Evidence{ev}, StrictDigest: true, Limits: curator.DefaultLimits()}, edits, []curator.Claim{claim})
}

// A sentence is quoted only when it is a whole sentence of the source. A span
// over a fragment cannot authorise text that drops the "never" around it.
func TestGroundEditsRejectsAQuotedFragment(t *testing.T) {
	const content = "# Contract\n\nConsumers must never deduplicate by `movement_id` alone.\n"
	const existing = "Some existing text here.\n"
	for name, quote := range map[string]string{
		"fragment-span":       "deduplicate by `movement_id` alone",
		"whole-sentence-span": "Consumers must never deduplicate by `movement_id` alone.",
	} {
		t.Run(name, func(t *testing.T) {
			v := groundOne(t, content, quote, "`movement_id`", existing, existing+"- deduplicate by `movement_id` alone.\n")
			if v == nil || v.Code != curator.CodeUnsupported {
				t.Fatalf("a fragment that drops a negation was accepted: %v", v)
			}
		})
	}
	// The whole sentence is still accepted.
	v := groundOne(t, content, "Consumers must never deduplicate by `movement_id` alone.", "`movement_id`", existing,
		existing+"- Consumers must never deduplicate by `movement_id` alone.\n")
	if v != nil {
		t.Fatalf("a whole quoted sentence was refused: %v", v)
	}
	// A whole sentence inside a longer quote counts as well.
	const two = "# Contract\n\nEvents carry a version. Consumers deduplicate by `event_id`.\n"
	v = groundOne(t, two, "Events carry a version. Consumers deduplicate by `event_id`.", "`event_id`", existing,
		existing+"Consumers deduplicate by `event_id`.\n")
	if v != nil {
		t.Fatalf("a whole sentence of a longer quote was refused: %v", v)
	}
}

// An update must not delete a statement that no cited claim replaces. A claim
// about something else does not authorise the deletion.
func TestGroundEditsRejectsAnUngroundedRemoval(t *testing.T) {
	const content = "# Contract\n\nConsumers deduplicate by `movement_id` and `version`.\n"
	const quote = "Consumers deduplicate by `movement_id` and `version`."
	v := groundOne(t, content, quote, "`movement_id`",
		"Rotate keys daily. Never log the signing key or the account number.\n", "Rotate keys daily.\n")
	if v == nil || v.Code != curator.CodeUnsupported {
		t.Fatalf("an unrelated claim authorised deleting a sentence: %v", v)
	}
	// Adding a quoted sentence does not pay for a deletion either.
	v = groundOne(t, content, quote, "`movement_id`",
		"Rotate keys daily. Never log the signing key or the account number.\n", "Rotate keys daily. "+quote+"\n")
	if v == nil || v.Code != curator.CodeUnsupported {
		t.Fatalf("a quoted addition authorised deleting a sentence: %v", v)
	}
	// A token swap grounded in the quote replaces the sentence it rewrites.
	v = groundOne(t, content, quote, "`movement_id`",
		"Consumers must deduplicate by `eventId`.\n", "Consumers must deduplicate by `movement_id`.\n")
	if v != nil {
		t.Fatalf("a grounded token swap was refused: %v", v)
	}
	// A quoted sentence that keeps all of the removed text extends it.
	v = groundOne(t, content, quote, "`movement_id`", "Consumers deduplicate by `movement_id`.\n", quote+"\n")
	if v != nil {
		t.Fatalf("a quoted extension of a sentence was refused: %v", v)
	}
	// Structural lines such as a heading may still be removed.
	v = groundOne(t, content, quote, "`movement_id`",
		"## Old heading\n\nConsumers must deduplicate by `eventId`.\n", "Consumers must deduplicate by `movement_id`.\n")
	if v != nil {
		t.Fatalf("removing a heading with a grounded swap was refused: %v", v)
	}
}
