package learning_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func rate(t *testing.T, rep learning.Report, id string) (num, den int64) {
	t.Helper()
	m := find(t, rep, id, nil)
	if m.Numerator == nil || m.Denominator == nil {
		t.Fatalf("%s has no numerator and denominator: %+v", id, m)
	}
	return *m.Numerator, *m.Denominator
}

// 36-B: the window is [from, to). A run completed exactly at from is in, a run
// completed exactly at to is out, and one a second before from is out.
func Test36BWindowBoundariesAreHalfOpen(t *testing.T) {
	r := newRig(t, 60)
	// Fixture runs: r17 completes at from, r15 one second before from, r16 at to.
	base := r.compute()
	if n, d := rate(t, base, learning.TaskSuccessRate); n != 7 || d != 10 {
		t.Fatalf("base %d/%d", n, d)
	}
	cases := []struct {
		name      string
		from, to  string
		num, den  int64
		completed int64
	}{
		{"one second after from drops the run at from", "2026-11-01T00:00:01Z", "2026-12-01T00:00:00Z", 6, 9, 14},
		{"to is exclusive, so the run at to is out", "2026-11-01T00:00:00Z", "2026-11-30T23:59:59Z", 7, 10, 15},
		{"a window ending at from holds the run one second before", "2026-10-31T00:00:00Z", "2026-11-01T00:00:00Z", 1, 1, 1},
		{"the next window holds the run completed at its from", "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z", 1, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := r.compute(func(p *learning.Params) { p.From, p.To = at(tc.from), at(tc.to) })
			n, d := rate(t, rep, learning.TaskSuccessRate)
			if n != tc.num || d != tc.den || rep.Completeness.Runs.Completed != tc.completed {
				t.Errorf("%d/%d over %d completed runs, want %d/%d over %d", n, d, rep.Completeness.Runs.Completed, tc.num, tc.den, tc.completed)
			}
		})
	}
	// Half-open also holds for retrieval events: one at from is in, one at to is out.
	n, d := rate(t, base, learning.RetrievalNoHitRate)
	if n != 3 || d != 10 {
		t.Errorf("retrieval %d/%d", n, d)
	}
	rep := r.compute(func(p *learning.Params) { p.From, p.To = at("2026-11-02T12:00:00Z"), at("2026-11-03T12:00:00Z") })
	if n, d := rate(t, rep, learning.RetrievalNoHitRate); d != 1 || n != 0 {
		t.Errorf("a window whose from is an event's time includes it and excludes one at to: %d/%d", n, d)
	}
}

// 36-B: a run received after as_of is a late arrival. It is excluded and
// counted, and recomputing later with a later as_of includes it.
func Test36BLateArrivalsAreExcludedCountedAndRevisable(t *testing.T) {
	r := newRig(t, 60)
	early := r.compute(func(p *learning.Params) { p.AsOf = at("2026-12-07T00:00:00Z") })
	if early.Completeness.Runs.LateArrivalsExcluded != 1 {
		t.Errorf("late arrivals %d", early.Completeness.Runs.LateArrivalsExcluded)
	}
	if n, d := rate(t, early, learning.TaskSuccessRate); n != 7 || d != 10 {
		t.Errorf("as_of before the late event %d/%d", n, d)
	}
	later := r.compute(func(p *learning.Params) { p.AsOf = at("2026-12-22T00:00:00Z") })
	if later.Completeness.Runs.LateArrivalsExcluded != 0 {
		t.Errorf("late arrivals %d", later.Completeness.Runs.LateArrivalsExcluded)
	}
	if n, d := rate(t, later, learning.TaskSuccessRate); n != 8 || d != 11 {
		t.Errorf("a later as_of revises the figure to include the late run: %d/%d", n, d)
	}
	if !containsAny(early.Notes, "late arrivals") {
		t.Errorf("the revision policy must be disclosed: %v", early.Notes)
	}
	// A report is a function of its inputs: the same as_of gives the same bytes.
	if a, b := normalised(t, early), normalised(t, r.compute(func(p *learning.Params) { p.AsOf = at("2026-12-07T00:00:00Z") })); a != b {
		t.Errorf("recomputing with the same as_of changed the report")
	}
}

// 36-B: offsets and the zone of a timestamp are resolved to UTC before the
// window is applied, so the same instant in two zones is the same report.
func Test36BTimezonesResolveToUTC(t *testing.T) {
	r := newRig(t, 60)
	now := at("2026-12-20T00:00:00Z")
	utc, err := learning.ParseParams("2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z", "", "", "", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, to string }{
		{"2026-11-01T02:00:00+02:00", "2026-12-01T00:00:00Z"},
		{"2026-10-31T19:00:00-05:00", "2026-11-30T19:00:00-05:00"},
		{"2026-11-01T09:30:00+09:30", "2026-12-01T05:30:00+05:30"},
	} {
		got, err := learning.ParseParams(tc.from, tc.to, "", "", "", now)
		if err != nil {
			t.Fatal(err)
		}
		if !got.From.Equal(utc.From) || !got.To.Equal(utc.To) || got.From.Location() != time.UTC || got.To.Location() != time.UTC {
			t.Errorf("%v %v: %v %v", tc.from, tc.to, got.From, got.To)
		}
		got.AsOf = r.fx.Window.AsOf
		utc.AsOf = r.fx.Window.AsOf
		rep, err := r.service().Compute(context.Background(), got)
		if err != nil {
			t.Fatal(err)
		}
		want, err := r.service().Compute(context.Background(), utc)
		if err != nil {
			t.Fatal(err)
		}
		if normalised(t, rep) != normalised(t, want) {
			t.Errorf("%v %v: the same instants gave a different report", tc.from, tc.to)
		}
		if !strings.HasSuffix(rep.Range.From.Format(time.RFC3339), "Z") {
			t.Errorf("range is not UTC: %v", rep.Range.From)
		}
	}
}

// 36-B: the task kind and release filters are exact, there is a bucket for runs
// without a task kind, and a filter a source cannot honour makes the measure
// unavailable instead of silently unfiltered.
func Test36BFiltersAreExactAndNeverSilentlyIgnored(t *testing.T) {
	r := newRig(t, 60)
	a, b := r.fx.RunReleases["A"], r.fx.RunReleases["B"]
	for _, tc := range []struct {
		name     string
		mutate   func(*learning.Params)
		num, den int64
	}{
		{"payment reconciliation", func(p *learning.Params) { p.TaskKind = "payment-reconciliation" }, 5, 7},
		{"refund handling", func(p *learning.Params) { p.TaskKind = "refund-handling" }, 1, 2},
		{"the unknown bucket", func(p *learning.Params) { p.TaskKind = learning.UnknownTaskKind }, 1, 1},
		{"a prefix is not a match", func(p *learning.Params) { p.TaskKind = "payment" }, 0, 0},
		{"release A, by the revision the run recorded", func(p *learning.Params) { p.Release = a }, 6, 8},
		{"release B", func(p *learning.Params) { p.Release = b }, 1, 2},
		{"a release nobody recorded", func(p *learning.Params) { p.Release = "1234567" }, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := r.compute(tc.mutate)
			n, d := rate(t, rep, learning.TaskSuccessRate)
			if n != tc.num || d != tc.den {
				t.Errorf("%d/%d, want %d/%d", n, d, tc.num, tc.den)
			}
			if d == 0 {
				if m := find(t, rep, learning.TaskSuccessRate, nil); m.Value != nil || m.Status != learning.StatusInsufficientData {
					t.Errorf("an empty cohort is null: %+v", m)
				}
			}
		})
	}
	// Release attribution follows the recorded run revision, not the active
	// pointer: changing the pointer changes no run figure.
	before := r.compute(func(p *learning.Params) { p.Release = a })
	r.exec(`UPDATE workspaces SET published_sha = $2 WHERE id = $1`, r.ws, b)
	after := r.compute(func(p *learning.Params) { p.Release = a })
	if n, d := rate(t, before, learning.TaskSuccessRate); func() bool { n2, d2 := rate(t, after, learning.TaskSuccessRate); return n != n2 || d != d2 }() {
		t.Errorf("moving the active pointer changed a run figure")
	}
	if after.Versions.ActiveRevision == nil || *after.Versions.ActiveRevision != b {
		t.Errorf("the active revision is reported as a version: %v", after.Versions.ActiveRevision)
	}

	pr := r.compute(func(p *learning.Params) { p.TaskKind = "payment-reconciliation" })
	if n, d := rate(t, pr, learning.ProposalAcceptanceRate); n != 4 || d != 4 {
		t.Errorf("proposals of payment gaps %d/%d", n, d)
	}
	if n, d := rate(t, pr, learning.VerifiedGapRate); n != 3 || d != 5 {
		t.Errorf("verified payment gaps %d/%d", n, d)
	}
	if n, d := rate(t, pr, learning.KnowledgeRecurrenceRate); n != 1 || d != 3 {
		t.Errorf("payment recurrence %d/%d", n, d)
	}
	for _, id := range []string{learning.RetrievalNoHitRate, learning.CriticalRegressions, learning.UnsafeExposure} {
		if m := find(t, pr, id, nil); m.Status != learning.StatusUnavailable || m.Reason != learning.ReasonFilterNotApplied || m.Value != nil {
			t.Errorf("%s ignores a filter it cannot apply: %+v", id, m)
		}
	}
	rel := r.compute(func(p *learning.Params) { p.Release = a })
	for _, id := range []string{learning.RetrievalNoHitRate, learning.ProposalAcceptanceRate, learning.GapResolutionLatency, learning.VerifiedGapRate, learning.KnowledgeRecurrenceRate, learning.CuratorCostPerAccepted} {
		if m := find(t, rel, id, nil); m.Status != learning.StatusUnavailable || m.Value != nil {
			t.Errorf("%s under a release filter: %+v", id, m)
		}
	}
	// Replay under a release filter keeps only comparisons of that release.
	only := r.compute(func(p *learning.Params) { p.Release = b })
	delta := find(t, only, learning.ReplayPairedDelta, map[string]string{"runner_kind": "fixture"})
	if *delta.Denominator != 6 || *delta.Numerator != -1 || !near(delta.Value, -100.0/6) {
		t.Errorf("release B replay delta %s/%s %s", learning.Int(delta.Numerator), learning.Int(delta.Denominator), learning.Num(delta.Value))
	}
	// A task filter on replay selects cases of that kind in every cohort.
	acc := r.compute(func(p *learning.Params) { p.TaskKind = "data-access" })
	d := find(t, acc, learning.ReplayPairedDelta, map[string]string{"runner_kind": "fixture"})
	if *d.Denominator != 4 || *d.Numerator != 1 || d.Status != learning.StatusInsufficientData || d.Reason != learning.ReasonBelowMinimum {
		t.Errorf("data-access replay %s/%s %s %s", learning.Int(d.Numerator), learning.Int(d.Denominator), d.Status, d.Reason)
	}
}

// 36-B: a zero denominator is null, with a reason, and is never zero. This holds
// for every ratio in an empty window.
func Test36BZeroDenominatorIsNullNeverZero(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute(func(p *learning.Params) {
		p.From, p.To, p.AsOf = at("2027-01-01T00:00:00Z"), at("2027-01-31T00:00:00Z"), at("2027-02-01T00:00:00Z")
	})
	nulls := 0
	for _, m := range rep.Metrics {
		switch m.Unit {
		case "ratio", "percentage_points", "seconds", "micros":
			if m.Value != nil {
				t.Errorf("%s %v has a value in an empty window: %s", m.ID, m.Cohort, learning.Num(m.Value))
			}
			if m.Status == learning.StatusOK {
				t.Errorf("%s reports ok on no data", m.ID)
			}
			nulls++
		}
		if m.Denominator != nil && *m.Denominator == 0 && (m.Value != nil || m.Reason != learning.ReasonZeroDenominator && m.Reason != learning.ReasonNoCohorts) {
			t.Errorf("%s: zero denominator gave %s (%q)", m.ID, learning.Num(m.Value), m.Reason)
		}
	}
	if nulls < 10 {
		t.Errorf("only %d rows checked", nulls)
	}
	if crit := find(t, rep, learning.CriticalRegressions, nil); crit.Value != nil || crit.Reason != learning.ReasonNoReceipts {
		t.Errorf("no receipts is not zero regressions: %+v", crit)
	}
	if rep.Completeness.Runs.IndependentCoverage != nil || rep.Completeness.Runs.KnownOutcomeCoverage != nil {
		t.Errorf("a coverage with no runs is null")
	}
}

// 36-B: a verified gap whose follow-up window has not elapsed is censored. It is
// counted and shown and never read as a gap that did not recur.
func Test36BCensoredRecurrenceIsNotNonRecurrence(t *testing.T) {
	r := newRig(t, 60)
	for _, tc := range []struct {
		name                        string
		asOf                        string
		elapsed, recurred, censored int64
		value                       *float64
	}{
		{"all but one window elapsed", "2026-12-20T00:00:00Z", 4, 1, 1, f(0.25)},
		{"two windows elapsed", "2026-12-05T00:00:00Z", 2, 1, 3, f(0.5)},
		{"none elapsed: null, not zero", "2026-11-25T00:00:00Z", 0, 0, 5, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := find(t, r.compute(func(p *learning.Params) { p.AsOf = at(tc.asOf) }), learning.KnowledgeRecurrenceRate, nil)
			if *m.Denominator != tc.elapsed || *m.Numerator != tc.recurred {
				t.Errorf("%d/%d, want %d/%d", *m.Numerator, *m.Denominator, tc.recurred, tc.elapsed)
			}
			if (tc.value == nil) != (m.Value == nil) || (tc.value != nil && !near(m.Value, *tc.value)) {
				t.Errorf("value %s", learning.Num(m.Value))
			}
			counts(t, m, map[string]int64{"censored_follow_up_not_elapsed": tc.censored})
			if tc.censored > 0 && !containsAny(m.Caveats, "censored") {
				t.Errorf("censoring must be disclosed: %v", m.Caveats)
			}
		})
	}
}

func f(v float64) *float64 { return &v }

// 36-B and 36-F: range limits and validation errors are typed, carry stable codes
// and fixed messages, and never echo the input.
func Test36BRangeLimitsAndValidation(t *testing.T) {
	now := at("2026-12-20T12:00:00Z")
	good := []struct {
		name, from, to string
		days           float64
	}{
		{"default is 30 days ending now", "", "", 30},
		{"only from is 30 days from it", "2026-11-01T00:00:00Z", "", 30},
		{"only to is the 30 days before it", "", "2026-12-01T00:00:00Z", 30},
		{"90 days is the limit", "2026-09-01T00:00:00Z", "2026-11-30T00:00:00Z", 90},
	}
	for _, tc := range good {
		t.Run(tc.name, func(t *testing.T) {
			p, err := learning.ParseParams(tc.from, tc.to, "", "", "", now)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.To.Sub(p.From).Hours() / 24; got != tc.days {
				t.Errorf("%v days", got)
			}
		})
	}
	bad := []struct {
		name, from, to, kind, release, breakdown string
		code                                     string
	}{
		{"over 90 days", "2026-09-01T00:00:00Z", "2026-11-30T00:00:01Z", "", "", "", "range_too_large"},
		{"to before from", "2026-12-01T00:00:00Z", "2026-11-01T00:00:00Z", "", "", "", "invalid_range"},
		{"empty window", "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z", "", "", "", "invalid_range"},
		{"from is not a time", "yesterday", "", "", "", "", "invalid_range"},
		{"date only", "2026-11-01", "", "", "", "", "invalid_range"},
		{"to is not a time", "", "2026-13-01T00:00:00Z", "", "", "", "invalid_range"},
		{"task kind too long", "", "", strings.Repeat("x", 129), "", "", "invalid_filter"},
		{"task kind with a control character", "", "", "a\x00b", "", "", "invalid_filter"},
		{"release is not a sha", "", "", "", "main", "", "invalid_filter"},
		{"release in upper case", "", "", "", "ABCDEF1234", "", "invalid_filter"},
		{"release too short", "", "", "", "abc", "", "invalid_filter"},
		{"unknown breakdown", "", "", "", "", "workspace", "invalid_filter"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := learning.ParseParams(tc.from, tc.to, tc.kind, tc.release, tc.breakdown, now)
			var inv *learning.InvalidError
			if !errors.As(err, &inv) || !errors.Is(err, learning.ErrInvalid) {
				t.Fatalf("not an invalid error: %v", err)
			}
			if inv.Code != tc.code {
				t.Errorf("code %q, want %q", inv.Code, tc.code)
			}
			for _, in := range []string{tc.from, tc.kind, tc.release, tc.breakdown} {
				if len(in) > 3 && strings.Contains(inv.Message, in) {
					t.Errorf("the message echoes the input: %q", inv.Message)
				}
			}
		})
	}
	// Compute validates too, so a caller that builds Params by hand cannot skip it.
	r := newRig(t, 60)
	if _, err := r.service().Compute(context.Background(), learning.Params{From: at("2026-01-01T00:00:00Z"), To: at("2026-06-01T00:00:00Z")}); !errors.Is(err, learning.ErrInvalid) {
		t.Errorf("an over-long window must be refused by the service: %v", err)
	}
}
