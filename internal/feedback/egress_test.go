package feedback

import "testing"

func TestClassifierEgressRedactsPersonalDataUnlessAllowed(t *testing.T) {
	in := ModelInput{Observation: "Limit is wrong, call +44 20 7946 0958 or mail jane.doe@example.test", KnowledgeURI: "kb://fixture/a"}
	got := ModelPolicy{Enabled: true, AllowDataTransfer: true}.egress(in)
	if got.Observation != "Limit is wrong, call [redacted-phone] or mail [redacted-email]" || got.KnowledgeURI != in.KnowledgeURI {
		t.Fatalf("egress = %+v", got)
	}
	if got := (ModelPolicy{Enabled: true, AllowDataTransfer: true, AllowPersonalData: true}).egress(in); got != in {
		t.Fatalf("allowed egress changed the input: %+v", got)
	}
}
