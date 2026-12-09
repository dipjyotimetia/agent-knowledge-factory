package learning_test

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
)

// Catch recall (ADR 0025): of the runs with a correction event, the share in
// which the agent also raised a human.flagged signal.
func TestFlagCatchRecall(t *testing.T) {
	r := newRig(t, 60)
	before := detail(t, find(t, r.compute(), learning.HumanCorrectionRate, nil), "flag_catch_recall")
	if before.Numerator == nil || *before.Numerator != 0 || before.Denominator == nil || *before.Denominator != 2 {
		t.Fatalf("catch recall without flags = %+v", before)
	}
	// Flag one of the two corrected runs, as its own actor, inside the window.
	r.exec(`INSERT INTO experience_events (workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,
		occurred_at,received_at,source,payload_digest,expires_at,flag_reason)
		SELECT s.workspace_id, gen_random_uuid(), s.actor_id, 'flag-'||s.run_id, s.run_id, 1, 'human.flagged', 900,
		       s.first_occurred_at, s.first_received_at, 'native', repeat('a',64), s.expires_at, 're_ask'
		  FROM experience_run_summaries s
		 WHERE s.workspace_id=$1 AND s.corrections > 0 AND NOT s.completion_conflict
		 ORDER BY s.run_id LIMIT 1`, r.ws)
	m := find(t, r.compute(), learning.HumanCorrectionRate, nil)
	after := detail(t, m, "flag_catch_recall")
	if after.Numerator == nil || *after.Numerator != 1 || *after.Denominator != 2 || !near(after.Value, 0.5) {
		t.Fatalf("catch recall with one flag = %+v", after)
	}
	counts(t, m, map[string]int64{"runs_with_flag": 1})
}
