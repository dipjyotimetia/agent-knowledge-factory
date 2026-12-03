package discovery_test

import (
	"context"
	"strings"
	"testing"
)

// Steering mining reads only learnable workspace-scoped corrections. An older
// filed instruction does not hide a newer one, and a personal preference never
// reaches a skill proposal.
func TestSteeringMiningUsesOnlyLearnableCorrectionsAndSkipsFiledOnes(t *testing.T) {
	r := newRig(t)
	r.withFeedback()
	ctx := context.Background()
	const (
		older = "The daily transfer limit is outdated: it should be 25,000. No, do use the ledger limit instead."
		newer = "The settlement cutoff is outdated: it should be 17:00. Instead use the cutoff table."
		mine  = "I prefer short answers. No, do it my way instead, my style is bullet points."
	)
	r.ingest(t, correctionRuns(limitURI, older, "qe-1"), "a-")
	r.ingest(t, correctionRuns("kb://banking/rules/cutoff", newer, "qe-2"), "b-")
	r.ingest(t, correctionRuns(styleURI, mine, "qe-3"), "c-")
	r.drain(t)

	filed := func() int {
		return r.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND client_event_id LIKE 'steering:%'`, r.ws)
	}
	for i, want := range []int{1, 1, 0} {
		n, err := r.svc.MineSteering(ctx)
		if err != nil || n != want {
			t.Fatalf("call %d: filed %d, want %d (%v)", i+1, n, want, err)
		}
	}
	if got := filed(); got != 2 {
		t.Fatalf("steering gaps = %d, want the two durable corrections", got)
	}
	if n := r.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND client_event_id LIKE 'steering:%' AND observed ILIKE '%my way%'`, r.ws); n != 0 {
		t.Fatal("a personal preference became a steering proposal")
	}
	if got := r.text(t, `SELECT string_agg(observed, '|') FROM gap_reports WHERE workspace_id=$1 AND client_event_id LIKE 'steering:%'`, r.ws); !strings.Contains(got, "cutoff") || !strings.Contains(got, "ledger") {
		t.Fatalf("observed = %s", got)
	}
}
