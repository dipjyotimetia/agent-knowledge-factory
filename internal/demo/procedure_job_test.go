package demo_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
)

// Test30FProcedureDiscoveryJobRestartAddsNothing runs the discovery job with
// procedure mining on twice, each time with a new service as after a worker
// restart. The second pass adds no candidate, gap or investigation.
func Test30FProcedureDiscoveryJobRestartAddsNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f := newProcedureFixture(t)
	f.ingest(f.runs...)
	runOnce := func(string) jobs.DiscoveryResult {
		res, err := jobs.Discovery{Service: f.discovery()}.Pass(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := runOnce("procedure-1-" + f.ws)
	if first.CandidatesCreated != 1 || first.BecameEligible != 1 || first.GapsCreated != 1 || first.Started != 1 {
		t.Fatalf("first = %+v", first)
	}
	second := runOnce("procedure-2-" + f.ws)
	if second.CandidatesCreated != 0 || second.GapsCreated != 0 || second.Started != 0 || second.Claimed != 0 {
		t.Fatalf("second = %+v", second)
	}
	if n := f.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, f.ws); n != 1 {
		t.Fatalf("gaps = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1 AND role='success'`, f.ws); n != 3 {
		t.Fatalf("links = %d", n)
	}
}
