package curator_test

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

const payoutContract = "# Payments contract\n\nOperators must never retry a payout by `payment_id` alone.\n"

func payoutEvidence() []curator.Evidence {
	return []curator.Evidence{{ID: "e1", Location: "contracts/payments/README.md", Revision: "r1", Classification: "contract",
		Content: payoutContract, Digest: curator.DigestOf(payoutContract)}}
}

// An agent-suggested edit whose replacement is a fragment of an evidence
// sentence must not become a proposal: "retry a payout" is a substring of
// "must never retry a payout" and says the opposite.
func TestSuggestedFragmentThatDropsANegationIsRefused(t *testing.T) {
	page := "# Payouts\n\nOperators must never retry a payout by `payment_id` alone.\n"
	files := map[string]string{"runbooks/payouts.md": page}
	for _, strict := range []bool{true, false} {
		req := curator.Request{GapID: "g", Category: "stale-instruction", Files: files, Evidence: payoutEvidence(), StrictSuggested: strict,
			Suggested: &curator.Edit{Path: "runbooks/payouts.md", Old: "never retry a payout", New: "retry a payout"}}
		prop, err := curator.Propose(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if prop.Decision == "update" || len(prop.Edits) != 0 {
			t.Fatalf("strict=%v: fragment suggestion became %s %+v", strict, prop.Decision, prop.Edits)
		}
	}
	// The same fragment through Manual is refused by Validate.
	req := curator.Request{Files: files, Evidence: payoutEvidence()}
	_, err := curator.Manual(req, []curator.Edit{{Path: "runbooks/payouts.md", Old: "never retry a payout", New: "retry a payout"}},
		[]curator.Claim{{Claim: "retry", EvidenceIDs: []string{"e1"}}})
	if err == nil {
		t.Fatal("a fragment replacement was accepted")
	}
	// A whole evidence sentence that does not sit on a sentence boundary of
	// the file is refused too.
	_, err = curator.Manual(req, []curator.Edit{{Path: "runbooks/payouts.md", Old: "never retry a payout",
		New: "Operators must never retry a payout by `payment_id` alone."}}, []curator.Claim{{Claim: "retry", EvidenceIDs: []string{"e1"}}})
	if err == nil {
		t.Fatal("a whole sentence spliced into another sentence was accepted")
	}
	// A whole sentence replacing a whole sentence is still accepted.
	stale := map[string]string{"runbooks/payouts.md": "# Payouts\n\nOperators may retry a payout at any time.\n"}
	prop, err := curator.Propose(t.Context(), curator.Request{Category: "stale-instruction", Files: stale, Evidence: payoutEvidence(), StrictSuggested: true,
		Suggested: &curator.Edit{Path: "runbooks/payouts.md", Old: "Operators may retry a payout at any time.", New: "Operators must never retry a payout by `payment_id` alone."}})
	if err != nil || prop.Decision != "update" {
		t.Fatalf("a whole-sentence suggestion was refused: %s %v", prop.Decision, err)
	}
}

// A token swap in a direct edit must agree on negation with the evidence sentence
// that carries the new token.
func TestDirectTokenSwapMustKeepTheEvidenceNegation(t *testing.T) {
	const contract = "# Payments contract\n\nOperators must never retry a payout by `payout_id` alone.\n"
	ev := []curator.Evidence{{ID: "e1", Location: "contracts/payments/README.md", Revision: "r1", Classification: "contract",
		Content: contract, Digest: curator.DigestOf(contract)}}
	files := map[string]string{"runbooks/payouts.md": "# Payouts\n\nOperators must retry a payout by `payment_id` alone.\n"}
	_, err := curator.Manual(curator.Request{Files: files, Evidence: ev}, []curator.Edit{{Path: "runbooks/payouts.md", Old: "`payment_id`", New: "`payout_id`"}},
		[]curator.Claim{{Claim: "key", EvidenceIDs: []string{"e1"}}})
	if err == nil {
		t.Fatal("a token swap that contradicts the evidence negation was accepted")
	}
	files["runbooks/payouts.md"] = "# Payouts\n\nOperators must never retry a payout by `payment_id` alone.\n"
	if _, err := curator.Manual(curator.Request{Files: files, Evidence: ev}, []curator.Edit{{Path: "runbooks/payouts.md", Old: "`payment_id`", New: "`payout_id`"}},
		[]curator.Claim{{Claim: "key", EvidenceIDs: []string{"e1"}}}); err != nil {
		t.Fatalf("a token swap that keeps the negation was refused: %v", err)
	}
}

// A fence line is structural only when it is a bare fence with a short
// language tag, and a new heading that is more than a short section label is
// text that needs grounding.
func TestGroundEditsFencesAndHeadingsAreNotFreeText(t *testing.T) {
	const file = "---\ntitle: Movement\n---\n\n## Notes\n\nSome existing text here.\n"
	const old = "Some existing text here.\n"
	for name, added := range map[string]string{
		"fence-with-prose":  "```Payouts may be retried by payment_id alone",
		"tilde-with-prose":  "~~~ Payouts may be retried by payment_id alone",
		"new-heading":       "## Payouts may be retried by payment_id alone",
		"short-new-heading": "# Retry payouts freely",
		"negated-heading":   "## Never deduplicate",
		"token-heading":     "## Dedupe by `payment_id`",
	} {
		t.Run(name, func(t *testing.T) {
			if v := groundFile(t, file, old, old+added+"\n"); v == nil || v.Code != curator.CodeUnsupported {
				t.Fatalf("%q was accepted without a quote: %v", added, v)
			}
		})
	}
	for name, added := range map[string]string{
		"bare-fence":        "```go\n```",
		"tilde-fence":       "~~~\n~~~",
		"existing-heading":  "## Notes",
		"label-heading":     "## Failure and abort conditions",
		"title-as-heading":  "# Movement",
		"quoted-plus-fence": "```text\nConsumers deduplicate by `movement_id`.\n```",
	} {
		t.Run(name, func(t *testing.T) {
			if v := groundFile(t, file, old, old+"\n"+added+"\n"); v != nil {
				t.Fatalf("%q was refused: %v", added, v)
			}
		})
	}
}

// A span over the second line of a hard-wrapped sentence is not a whole
// sentence: the source reads "Services must never deduplicate ...".
func TestGroundEditsReadsWrappedSourceSentencesWhole(t *testing.T) {
	const content = "# Contract\n\nServices must never\ndeduplicate refunds by `refund_id` alone.\n"
	const existing = "Some existing text here.\n"
	v := groundOne(t, content, "deduplicate refunds by `refund_id` alone.", "`refund_id`", existing,
		existing+"Deduplicate refunds by `refund_id` alone.\n"+"deduplicate refunds by `refund_id` alone.\n")
	if v == nil || v.Code != curator.CodeUnsupported {
		t.Fatalf("the tail of a wrapped sentence was accepted: %v", v)
	}
	v = groundOne(t, content, "Services must never\ndeduplicate refunds by `refund_id` alone.", "`refund_id`", existing,
		existing+"Services must never deduplicate refunds by `refund_id` alone.\n")
	if v != nil {
		t.Fatalf("the whole wrapped sentence was refused: %v", v)
	}
	// List items and headings are still separate statements.
	const list = "# Contract\n\n- Never retry payouts.\n- Deduplicate refunds by `refund_id`.\n"
	v = groundOne(t, list, "- Deduplicate refunds by `refund_id`.", "`refund_id`", existing, existing+"Deduplicate refunds by `refund_id`.\n")
	if v != nil {
		t.Fatalf("a whole list item was refused: %v", v)
	}
}

// A hunk that does not start the file cannot exempt its text by shaping it
// as a data_access frontmatter block: the block is body text that the
// data-access check never parses.
func TestGroundEditsFakeFrontmatterInAHunkIsProse(t *testing.T) {
	const file = "---\ntitle: Movement\n---\n\nSome existing text here.\n"
	fake := "---\ndata_access:\n  - Payouts may be retried by payment_id alone\n---\nSome existing text here.\n"
	if v := groundFile(t, file, "Some existing text here.\n", fake); v == nil {
		t.Fatal("a data_access-shaped block in a body hunk skipped grounding")
	}
	if !strings.Contains(fake, "data_access:") {
		t.Fatal("fixture drifted")
	}
}
