package curator_test

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

const piiLine = "Escalate to ops.lead@acme.example or +44 20 7946 0958.\n"

// piiRig is the standard rig with personal data in the evidence, the gap and
// an existing knowledge file.
func piiRig(t *testing.T) (*rig, string) {
	r := newRig(t)
	content := policyDoc + piiLine
	ev := policyEvidence("labelling-policy", "policy", content)
	r.backend.evidence[ev.ID] = ev
	r.backend.gap.Observed = "Printed labels fail scanning; reporter jane.doe@example.test"
	r.backend.base.Files["runbooks/dock-safety.md"] += "Dock lead: call 415-555-1212.\n"
	return r, content
}

func draftFor(content string) map[string]any {
	d := clone(validDraft())
	span0(d)["digest"] = curator.DigestOf(content)
	return d
}

func TestPersonalDataInEvidenceIsMaskedAndGroundingStillVerifies(t *testing.T) {
	r, content := piiRig(t)
	r.provider.steps = []step{
		reply(act("read_evidence", map[string]any{"id": "labelling-policy"})),
		reply(act("search_knowledge", map[string]any{"query": "dock lead", "limit": 3})),
		reply(act("read_knowledge", map[string]any{"uri": "kb://ops/runbooks/dock-safety"})),
		reply(act("propose_patch", draftFor(content))),
	}
	r.ic.Budget.MaxModelCalls = 5
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	mustActionable(t, dec)
	prompts := r.provider.prompts()
	for _, leaked := range []string{"ops.lead", "acme.example", "7946", "jane.doe", "415-555"} {
		if strings.Contains(prompts, leaked) {
			t.Fatalf("personal data %q reached the provider", leaked)
		}
	}
	if !strings.Contains(prompts, `"personal_data_masked":true`) || !strings.Contains(prompts, "Reprints require a supervisor.") {
		t.Fatal("the masked evidence view was not shown")
	}
	if policy.ContainsPII(prompts) {
		t.Fatal("a prompt still holds personal data")
	}
	// The span verifies against the stored, unmasked bytes.
	ev := r.backend.evidence["labelling-policy"]
	if quote, v := curator.VerifySpan(dec.Claims[0].Spans[0], ev, true, curator.DefaultLimits()); v != nil || quote != newSent {
		t.Fatalf("span does not verify: %v %q", v, quote)
	}
}

func TestQuoteCopiedFromAMaskedRegionFailsGrounding(t *testing.T) {
	r, content := piiRig(t)
	masked := strings.TrimSuffix(policy.MaskPII(piiLine), "\n")
	if masked == strings.TrimSuffix(piiLine, "\n") {
		t.Fatal("fixture holds no detectable personal data")
	}
	d := draftFor(content)
	hunk0(d)["new"] = newSent + " " + masked
	span0(d)["quote"] = masked
	r.provider.steps = []step{
		reply(act("read_evidence", map[string]any{"id": "labelling-policy"})),
		reply(act("propose_patch", d)),
		reply(act("propose_patch", d)),
		reply(act("propose_patch", d)),
	}
	r.ic.Budget.MaxModelCalls = 5
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	if dec.Actionable() {
		t.Fatalf("a quote of masked bytes was accepted: %+v", dec)
	}
}

func TestPersonalDataReachesTheProviderOnlyWhenAllowed(t *testing.T) {
	r, content := piiRig(t)
	r.cur.Policy.AllowPersonalData = true
	r.provider.steps = []step{
		reply(act("read_evidence", map[string]any{"id": "labelling-policy"})),
		reply(act("propose_patch", draftFor(content))),
	}
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	mustActionable(t, dec)
	prompts := r.provider.prompts()
	if !strings.Contains(prompts, "ops.lead@acme.example") || strings.Contains(prompts, "personal_data_masked") {
		t.Fatal("an allowed workspace did not see the evidence as stored")
	}
}

func TestSecretEvidenceIsStillWithheld(t *testing.T) {
	r := newRig(t)
	ev := policyEvidence("labelling-policy", "policy", policyDoc+"token=ghp_abcdefghijklmnopqrstuvwxyz0123\n")
	r.backend.evidence[ev.ID] = ev
	r.cur.Policy.AllowPersonalData = true
	r.provider.steps = []step{
		reply(act("read_evidence", map[string]any{"id": "labelling-policy"})),
		reply(act("abstain", map[string]any{"reason": "insufficient-evidence"})),
	}
	if _, err := r.run(); err != nil {
		t.Fatal(err)
	}
	if p := r.provider.prompts(); !strings.Contains(p, `"content_withheld":true`) || strings.Contains(p, "ghp_") {
		t.Fatal("secret evidence reached the provider")
	}
}
