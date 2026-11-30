package learning_test

import (
	"math"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
)

// 36-A: the hand-calculated fixture matches every metric's exact numerator,
// denominator and value, including duplicates, pending, unknown and invalid
// trials. The expected rows are in examples/banking/tests/metrics-fixture.json.
func Test36AFixtureMatchesTheHandCalculatedMetrics(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute()
	if len(rep.Metrics) != len(r.fx.Expected.All) {
		for _, m := range rep.Metrics {
			t.Logf("got %s %v value=%v num=%v den=%v", m.ID, m.Cohort, m.Value, m.Numerator, m.Denominator)
		}
		t.Fatalf("report has %d rows, the fixture expects %d", len(rep.Metrics), len(r.fx.Expected.All))
	}
	for _, want := range r.fx.Expected.All {
		got := find(t, rep, want.ID, r.ids.Resolve(want.Cohort))
		if !equalInt(got.Numerator, want.Numerator) || !equalInt(got.Denominator, want.Denominator) {
			t.Errorf("%s %v: numerator/denominator %s/%s, want %s/%s", want.ID, want.Cohort, learning.Int(got.Numerator), learning.Int(got.Denominator), learning.Int(want.Numerator), learning.Int(want.Denominator))
		}
		if got.Status != learning.Status(want.Status) || got.Reason != want.Reason {
			t.Errorf("%s %v: status %s reason %q, want %s %q", want.ID, want.Cohort, got.Status, got.Reason, want.Status, want.Reason)
		}
		if (got.Value == nil) != (want.Value == nil) || (got.Value != nil && math.Abs(*got.Value-*want.Value) > 1e-9) {
			t.Errorf("%s %v: value %s, want %s", want.ID, want.Cohort, learning.Num(got.Value), learning.Num(want.Value))
		}
		if want.SampleSize != nil && got.SampleSize != *want.SampleSize {
			t.Errorf("%s %v: sample size %d, want %d", want.ID, want.Cohort, got.SampleSize, *want.SampleSize)
		}
	}
}

func equalInt(a, b *int64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}
