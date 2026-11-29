package curator_test

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// 29-C: feedback is an observation. A correction the people said and no
// authoritative source supports can never become an edit, however the model
// words it, and no feedback ID outside the attempt can be read or cited.
func Test29CUnsupportedFeedbackCorrectionCannotBecomeEvidence(t *testing.T) {
	// The person's claim contradicts the policy. It is exactly what an unsupported
	// correction looks like.
	const claimed = "Warehouse staff must print the pallet label using the `forged_code` field."
	cases := []struct {
		name   string
		mutate func(d map[string]any, r *rig)
		reason string
		detail string
	}{
		{"quote-from-the-feedback-text", func(d map[string]any, r *rig) {
			r.backend.feedback["fb-1"] = curator.FeedbackView{ID: "fb-1", KnowledgeURI: "kb://ops/runbooks/pallet-labelling", Revision: "base-sha-1", Observation: claimed, Kind: "domain-correction", Scope: "workspace", Authority: "reviewer-attested"}
			hunk0(d)["new"] = claimed
			claim0(d)["value"] = "forged_code"
			span0(d)["quote"] = claimed
		}, curator.ReasonValidation, "span-quote-mismatch"},
		{"feedback-id-as-the-evidence-source", func(d map[string]any, _ *rig) { span0(d)["snapshot_id"] = "fb-1" }, curator.ReasonValidation, "span-unresolved"},
		{"feedback-quote-in-the-policy-snapshot", func(d map[string]any, r *rig) {
			hunk0(d)["new"] = "Labels do not scan unless staff use `sscc_code`."
			span0(d)["quote"] = "labels do not scan"
		}, curator.ReasonValidation, "span-quote-mismatch"},
		{"reviewer-attestation-is-not-a-source", func(d map[string]any, r *rig) {
			ev := r.backend.evidence["labelling-policy"]
			ev.Classification = "secondary"
			r.backend.evidence["labelling-policy"] = ev
			r.backend.feedback["fb-1"] = curator.FeedbackView{ID: "fb-1", Authority: "source-backed", Kind: "domain-correction", Scope: "workspace", Status: "linked", Observation: "use sscc_code"}
		}, curator.ReasonSecondaryOnly, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			draft := clone(validDraft())
			tc.mutate(draft, r)
			draft["feedback_ids"] = []string{"fb-1"}
			r.provider.dynamic = func(call int, _ curator.CompletionRequest) step {
				switch call {
				case 0:
					return reply(act("read_feedback", map[string]any{"id": "fb-1"}))
				case 1:
					return reply(act("read_evidence", map[string]any{"id": "labelling-policy"}))
				}
				return reply(act("propose_patch", draft))
			}
			r.ic.Budget.MaxModelCalls = 6
			dec, err := r.run()
			if err != nil {
				t.Fatal(err)
			}
			if dec.Actionable() || len(dec.Edits) != 0 {
				t.Fatalf("an unsupported correction became an edit: %+v", dec)
			}
			if dec.AbstainReason != tc.reason || (tc.detail != "" && !strings.Contains(dec.ReasonDetail, tc.detail)) {
				t.Fatalf("reason = %s/%s, want %s/%s", dec.AbstainReason, dec.ReasonDetail, tc.reason, tc.detail)
			}
		})
	}
}

func Test29CFeedbackReadsAreScopedAndLabelledAsObservations(t *testing.T) {
	r := newRig(t)
	r.backend.feedback["fb-1"] = curator.FeedbackView{ID: "fb-1", KnowledgeURI: "kb://ops/runbooks/pallet-labelling", Revision: "base-sha-1", Observation: "labels do not scan",
		Kind: "domain-correction", Scope: "workspace", Authority: "unverified", Status: "classified"}
	r.backend.feedback["fb-other"] = curator.FeedbackView{ID: "fb-other", Observation: "from another attempt"}
	r.provider.steps = []step{reply(act("read_feedback", map[string]any{"id": "fb-1"})), reply(act("read_feedback", map[string]any{"id": "fb-other"}))}
	r.ic.Budget.MaxModelCalls = 4
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	mustAbstain(t, dec, curator.ReasonScope)
	prompts := r.provider.prompts()
	if !strings.Contains(prompts, "observation-not-evidence") || !strings.Contains(prompts, `"authority":"unverified"`) {
		t.Fatal("the feedback result was not labelled as an observation with its classification")
	}
	if strings.Contains(prompts, "from another attempt") {
		t.Fatal("feedback outside the attempt reached the model")
	}
	// Citing an id the attempt was not offered is a scope violation.
	r2 := newRig(t)
	draft := clone(validDraft())
	draft["feedback_ids"] = []string{"fb-unlinked"}
	r2.provider.steps = []step{reply(act("read_evidence", map[string]any{"id": "labelling-policy"})), reply(act("propose_patch", draft))}
	r2.ic.Budget.MaxModelCalls = 4
	dec, err = r2.run()
	if err != nil {
		t.Fatal(err)
	}
	mustAbstain(t, dec, curator.ReasonScope)
}
