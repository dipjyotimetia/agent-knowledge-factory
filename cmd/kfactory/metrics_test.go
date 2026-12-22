package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning/metricstest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 36-F: `kfactory metrics learning` prints the same report as the service in
// JSON and Markdown, audits the export under the configured operator identity,
// validates its range and fails without output when the database cannot answer.
func Test36FMetricsLearningCommand(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "metrics-cli-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws, RetentionDays: 60}); err != nil {
		t.Fatal(err)
	}
	fx := metricstest.Load(t)
	fx.Seed(t, admin, app, ws)
	old := metricsClock
	metricsClock = func() time.Time { return fx.Window.AsOf }
	t.Cleanup(func() { metricsClock = old })
	t.Setenv("AKF_DATABASE_URL", testutil.AppDSN())
	t.Setenv("AKF_OPERATOR_ID", "")
	t.Setenv("AKF_WORKSPACE_ID", "")
	dir := t.TempDir()
	tariff := fx.Config.Tariff
	thresholds := fmt.Sprintf("metrics:\n  min_sample: %d\n  min_replay_pairs: %d\n  follow_up_days: %d\n  suppress_breakdown_below: %d\n  tariff:\n    version: %s\n    currency: %s\n    input_micros_per_1k: %d\n    output_micros_per_1k: %d\n",
		fx.Config.MinSample, fx.Config.MinReplayPairs, fx.Config.FollowUpDays, fx.Config.SuppressBelow, tariff.Version, tariff.Currency, tariff.InputMicrosPer1K, tariff.OutputMicrosPer1K)
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	withOperator := write("operator.yaml", fmt.Sprintf("workspace:\n  workspace_id: %s\noperator:\n  actor_id: ops-lead\n%s", ws, thresholds))
	noOperator := write("anonymous.yaml", fmt.Sprintf("workspace:\n  workspace_id: %s\n%s", ws, thresholds))
	run := func(args ...string) (string, error) {
		cmd := newRoot()
		var out bytes.Buffer
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"metrics", "learning"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	window := []string{"--from", "2026-11-01T00:00:00Z", "--to", "2026-12-01T00:00:00Z"}

	svc := learningmetrics.New(app, ws, fx.Config.Metrics())
	svc.Now = metricsClock
	report, err := svc.Compute(context.Background(), learningmetrics.Params{From: fx.Window.From, To: fx.Window.To})
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := learningmetrics.Render(report, learningmetrics.FormatJSON)
	wantMD, _ := learningmetrics.Render(report, learningmetrics.FormatMarkdown)

	out, err := run(append([]string{"--config", withOperator, "--format", "json"}, window...)...)
	if err != nil {
		t.Fatal(err)
	}
	if out != string(wantJSON) {
		t.Errorf("the command's JSON differs from the service's report")
	}
	out, err = run(append([]string{"--config", withOperator, "--format", "markdown"}, window...)...)
	if err != nil {
		t.Fatal(err)
	}
	if out != string(wantMD) || !strings.HasPrefix(out, "# Learning effectiveness report") {
		t.Errorf("the command's Markdown differs from the service's report")
	}

	var actors, actions []string
	if err := app.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT actor, action FROM audit_events WHERE workspace_id = $1 AND object_type = 'learning_metrics' ORDER BY chain_seq`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a, b string
			if err := rows.Scan(&a, &b); err != nil {
				return err
			}
			actors, actions = append(actors, a), append(actions, b)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(actors, ",") != "ops-lead,ops-lead" || strings.Join(actions, ",") != "learning-metrics-exported,learning-metrics-exported" {
		t.Errorf("audit %v %v", actors, actions)
	}

	// No default privilege: without an operator identity nothing is printed.
	if out, err := run(append([]string{"--config", noOperator}, window...)...); err == nil || out != "" || !strings.Contains(err.Error(), "operator.actor_id") {
		t.Errorf("anonymous export: %q %v", out, err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown format", []string{"--format", "csv"}, "--format"},
		{"over 90 days", []string{"--from", "2026-01-01T00:00:00Z", "--to", "2026-06-01T00:00:00Z"}, "90 days"},
		{"bad time", []string{"--from", "yesterday"}, "RFC 3339"},
		{"bad release", []string{"--release", "main"}, "release"},
		{"wrong workspace", []string{"--workspace", "someone-else"}, "match"},
	} {
		out, err := run(append([]string{"--config", withOperator}, tc.args...)...)
		if err == nil || out != "" || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q %v", tc.name, out, err)
		}
		if strings.Contains(fmt.Sprint(err), "yesterday") || strings.Contains(fmt.Sprint(err), "main") && tc.name == "bad release" {
			t.Errorf("%s: the error echoes the input: %v", tc.name, err)
		}
	}

	// An unreachable database is an error and prints nothing.
	t.Setenv("AKF_DATABASE_URL", "postgres://akf_app:akf@127.0.0.1:1/akf_missing?sslmode=disable&connect_timeout=1")
	if out, err := run(append([]string{"--config", withOperator}, window...)...); err == nil || out != "" {
		t.Errorf("an unreachable database must fail without output: %q %v", out, err)
	}
}
