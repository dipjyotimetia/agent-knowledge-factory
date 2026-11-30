package demo_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning/metricstest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func metric(t *testing.T, rep learningmetrics.Report, id string) learningmetrics.Metric {
	t.Helper()
	for _, m := range rep.Metrics {
		if m.ID == id && len(m.Cohort) == 0 {
			return m
		}
	}
	t.Fatalf("no metric %s", id)
	return learningmetrics.Metric{}
}

func detailCount(t *testing.T, m learningmetrics.Metric, name string) int64 {
	t.Helper()
	for _, d := range m.Details {
		if d.Name == name {
			if d.Value == nil {
				t.Fatalf("%s.%s is null", m.ID, name)
			}
			return int64(*d.Value)
		}
	}
	t.Fatalf("%s has no detail %s", m.ID, name)
	return 0
}

// assertMeasuredDemoMetrics reports the learning metrics of the banking cycle
// that just ran and checks them against the stored rows the cycle left, counted
// independently in SQL. What the demo shows is what it measured: one canonical
// gap (its duplicate is not counted twice), retrieval events counted from the
// log, and null, not zero, for the measures that have no data because the cycle
// recorded no agent runs, no replay and no receipts of a release.
func assertMeasuredDemoMetrics(ctx context.Context, t *testing.T, app *postgres.DB, link bool) {
	t.Helper()
	svc := learningmetrics.New(app, "banking-demo", config.Metrics{MinSample: 1})
	now := time.Now().UTC()
	rep, err := svc.Compute(ctx, learningmetrics.Params{From: now.Add(-6 * time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	var canonical, events, verifiedEvents, mergeLinks int64
	if err := app.WithWorkspace(ctx, "banking-demo", func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id='banking-demo' AND canonical_gap_id IS NULL`).Scan(&canonical); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM query_logs WHERE workspace_id='banking-demo'`).Scan(&events); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_events WHERE workspace_id='banking-demo' AND to_state='verified'`).Scan(&verifiedEvents); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM proposal_merge_links WHERE workspace_id='banking-demo'`).Scan(&mergeLinks)
	}); err != nil {
		t.Fatal(err)
	}
	lat := metric(t, rep, learningmetrics.GapResolutionLatency)
	if got := detailCount(t, lat, "cohort_gaps"); got != canonical || got != 1 {
		t.Errorf("the demo has %d canonical gap, the report counts %d", canonical, got)
	}
	if detailCount(t, lat, "gaps_published") != 1 || lat.Value == nil || *lat.Value < 0 {
		t.Errorf("the gap was published: %+v", lat)
	}
	if got := detailCount(t, lat, "gaps_verified"); got != verifiedEvents || (got == 1) != link {
		t.Errorf("verified events %d, report %d, linked %t", verifiedEvents, got, link)
	}
	if detailCount(t, lat, "open_backlog") != 0 {
		t.Errorf("the demo gap is not open")
	}
	if got := metric(t, rep, learningmetrics.RetrievalNoHitRate); got.SampleSize != events || events == 0 || got.Denominator == nil || *got.Denominator != events {
		t.Errorf("retrieval events logged %d, report %+v", events, got)
	}
	// No run was recorded, so there is nothing to divide: null, never zero.
	for _, id := range []string{learningmetrics.TaskSuccessRate, learningmetrics.HumanCorrectionRate, learningmetrics.RecurringKnowledgeFailure} {
		if m := metric(t, rep, id); m.Value != nil || m.Status != learningmetrics.StatusInsufficientData || m.Reason != learningmetrics.ReasonZeroDenominator {
			t.Errorf("%s with no runs: %+v", id, m)
		}
	}
	// A replay was not run in this cycle: a missing cohort, not a pass.
	if m := metric(t, rep, learningmetrics.ReplayPairedDelta); m.Value != nil || m.Reason != learningmetrics.ReasonNoCohorts {
		t.Errorf("replay delta without a replay: %+v", m)
	}
	if got := metric(t, rep, learningmetrics.ProposalAcceptanceRate); got.Denominator == nil || *got.Denominator < mergeLinks {
		t.Errorf("merged proposals %d, report %+v", mergeLinks, got)
	}
}

// 36-F: the banking demo reports the figures of the synthetic metrics fixture:
// the same rows give the same numerators and denominators, so a reader of the
// demo sees measured values and the labelled fixture, not targets.
func Test36FDemoReportsMeasuredFixtureOutcomes(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	fx := metricstest.Load(t)
	if !fx.Synthetic {
		t.Fatal("the fixture must be labelled synthetic")
	}
	ws := "banking-metrics-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: "Banking metrics fixture", RetentionDays: 60}); err != nil {
		t.Fatal(err)
	}
	ids := fx.Seed(t, admin, app, ws)
	svc := learningmetrics.New(app, ws, fx.Config.Metrics())
	svc.Now = func() time.Time { return fx.Window.AsOf }
	rep, err := svc.Compute(context.Background(), learningmetrics.Params{From: fx.Window.From, To: fx.Window.To})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range fx.Expected.All {
		var got *learningmetrics.Metric
		for i := range rep.Metrics {
			m := &rep.Metrics[i]
			match := m.ID == want.ID
			for k, v := range ids.Resolve(want.Cohort) {
				match = match && m.Cohort[k] == v
			}
			if match {
				got = m
			}
		}
		if got == nil {
			t.Errorf("%s %v is not in the report", want.ID, want.Cohort)
			continue
		}
		if (got.Numerator == nil) != (want.Numerator == nil) || (got.Numerator != nil && *got.Numerator != *want.Numerator) ||
			(got.Denominator == nil) != (want.Denominator == nil) || (got.Denominator != nil && *got.Denominator != *want.Denominator) ||
			string(got.Status) != want.Status {
			t.Errorf("%s %v: %s/%s %s, want %s/%s %s", want.ID, want.Cohort, learningmetrics.Int(got.Numerator), learningmetrics.Int(got.Denominator), got.Status,
				learningmetrics.Int(want.Numerator), learningmetrics.Int(want.Denominator), want.Status)
		}
	}
}
