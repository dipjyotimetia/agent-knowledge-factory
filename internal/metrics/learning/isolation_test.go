package learning_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
)

// 36-E: another workspace's rows never enter a report, whatever they hold. A
// second workspace is seeded with failures, empty retrievals and a gap, under the
// same release and task kind names, and the first workspace's report does not
// change by a byte. The second sees only its own rows.
func Test36ECrossWorkspaceRowsNeverEnterAReport(t *testing.T) {
	r := newRig(t, 60)
	want := normalised(t, r.compute(func(p *learning.Params) { p.Breakdown = "task_kind" }))

	other := "metrics-other-" + uuid.NewString()
	if err := r.admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: other, DisplayName: other, RetentionDays: 60}); err != nil {
		t.Fatal(err)
	}
	cross := r.fx.Cross()
	cross.Seed(t, r.admin, r.app, other)
	if got := normalised(t, r.compute(func(p *learning.Params) { p.Breakdown = "task_kind" })); got != want {
		t.Fatalf("another workspace's rows changed the report")
	}

	svc := learning.New(r.app, other, config.Metrics{MinSample: 1, MinReplayPairs: 1})
	rep, err := svc.Compute(context.Background(), r.params())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Workspace != other {
		t.Errorf("workspace %s", rep.Workspace)
	}
	if n, d := rate(t, rep, learning.TaskSuccessRate); n != 0 || d != 3 {
		t.Errorf("the other workspace has three failed runs: %d/%d", n, d)
	}
	if n, d := rate(t, rep, learning.RetrievalNoHitRate); n != 2 || d != 2 {
		t.Errorf("retrieval of the other workspace %d/%d", n, d)
	}
	lat := find(t, rep, learning.GapResolutionLatency, nil)
	counts(t, lat, map[string]int64{"cohort_gaps": 1, "gaps_published": 1})
	if m := find(t, rep, learning.ProposalAcceptanceRate, nil); *m.Denominator != 0 {
		t.Errorf("the other workspace has no proposals: %d", *m.Denominator)
	}
	if rows := find(t, rep, learning.ReplayTaskSuccess, nil); rows.Status != learning.StatusInsufficientData || rows.Reason != learning.ReasonNoCohorts {
		t.Errorf("replay of the other workspace must be empty: %+v", rows)
	}
}

// 36-E: the retention policy and the completeness of the data are part of the
// report. When the window starts before the retention floor, the figures that
// read expiring data carry a caveat, and the completeness block says so.
func Test36ERetentionAndCompletenessCaveatsAreVisible(t *testing.T) {
	r := newRig(t, 60)
	if rep := r.compute(); rep.Completeness.Retention.WindowStartsBeforeFloor || !rep.Completeness.Retrieval.WindowRetained {
		t.Fatalf("a 60 day policy retains the window: %+v", rep.Completeness.Retention)
	}
	r.exec(`UPDATE workspaces SET retention_days = 30 WHERE id = $1`, r.ws)
	rep := r.compute()
	ret := rep.Completeness.Retention
	if ret.Days != 30 || !ret.WindowStartsBeforeFloor || !ret.Floor.Equal(at("2026-11-20T00:00:00Z")) || rep.Completeness.Retrieval.WindowRetained {
		t.Errorf("retention %+v", ret)
	}
	for _, id := range []string{learning.TaskSuccessRate, learning.RecurringKnowledgeFailure, learning.HumanCorrectionRate, learning.RetrievalNoHitRate} {
		if m := find(t, rep, id, nil); !containsAny(m.Caveats, "retention floor") {
			t.Errorf("%s has no retention caveat: %v", id, m.Caveats)
		}
	}
	if m := find(t, rep, learning.GapResolutionLatency, nil); containsAny(m.Caveats, "retention floor") {
		t.Errorf("gap receipts are retained; no retention caveat belongs on latency")
	}
	for _, want := range []string{"retention", "coverage", "late arrivals"} {
		if md := learning.Markdown(rep); !contains([]string{md}, want) {
			t.Errorf("the Markdown report omits %q", want)
		}
	}
	// Completeness counters are explicit: known outcomes, runs with a revision,
	// retrieval telemetry and independent proof.
	c := rep.Completeness
	if c.Runs.KnownOutcome == 0 || c.Runs.WithRevision == 0 || c.Retrieval.ObservedEvents == 0 || c.Runs.IndependentOutcome == 0 {
		t.Errorf("completeness counters %+v %+v", c.Runs, c.Retrieval)
	}
}

// 36-E: breakdown groups below the configured size are suppressed, so a very
// small cohort cannot single out a run or an actor, and the suppressed groups
// are counted rather than hidden.
func Test36EBreakdownSuppressesSmallGroups(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute(func(p *learning.Params) { p.Breakdown = learning.ByTaskKind })
	b := find(t, rep, learning.TaskSuccessRate, nil).Breakdown
	if b == nil || b.By != "task_kind" || b.MinGroup != 3 {
		t.Fatalf("breakdown %+v", b)
	}
	if len(b.Groups) != 1 || b.Groups[0].Key != "payment-reconciliation" || b.Groups[0].Numerator != 5 || b.Groups[0].Denominator != 7 || b.SuppressedGroups != 2 {
		t.Errorf("groups %+v suppressed %d", b.Groups, b.SuppressedGroups)
	}
	byRelease := r.compute(func(p *learning.Params) { p.Breakdown = learning.ByRelease })
	rb := find(t, byRelease, learning.TaskSuccessRate, nil).Breakdown
	if len(rb.Groups) != 1 || rb.Groups[0].Key != r.fx.RunReleases["A"] || rb.Groups[0].Denominator != 8 || rb.SuppressedGroups != 1 {
		t.Errorf("release groups %+v suppressed %d", rb.Groups, rb.SuppressedGroups)
	}
	if plain := find(t, r.compute(), learning.TaskSuccessRate, nil); plain.Breakdown != nil {
		t.Errorf("no breakdown was requested")
	}
	// Suppression is by denominator, so a group that would identify one run
	// never appears under its key.
	for _, m := range byRelease.Metrics {
		if m.Breakdown == nil {
			continue
		}
		for _, g := range m.Breakdown.Groups {
			if g.Denominator < int64(m.Breakdown.MinGroup) {
				t.Errorf("%s shows a group of %d", m.ID, g.Denominator)
			}
		}
	}
}
