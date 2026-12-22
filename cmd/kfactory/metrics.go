package main

import (
	"errors"
	"time"

	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

// metricsClock is the report clock. Tests replace it.
var metricsClock = time.Now

type metricsFlags struct {
	from, to, taskKind, release, breakdown, format string
}

func newMetrics(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "metrics",
		Short: "Read learning effectiveness metrics",
		Long: `Metrics are computed on demand from stored events and receipts. They are
observations and controlled replay results, not proof of causality.`,
	}
	cmd.AddCommand(newMetricsLearning(g))
	return cmd
}

func newMetricsLearning(g *globals) *cobra.Command {
	var f metricsFlags
	cmd := &cobra.Command{
		Use: "learning", Args: cobra.NoArgs,
		Short: "Print the learning effectiveness report for a window",
		Long: `Print the learning effectiveness report for the window [from, to), in UTC. The
window defaults to the last 30 days and may not exceed 90 days. The report has
the schema in schemas/learning-metrics.schema.json: per metric a value, a unit,
a numerator, a denominator, a sample size and a status (ok, insufficient-data or
unavailable), plus the source definitions, the data completeness and the
caveats. A figure with no denominator is null, never zero.

It reads with the application database role and needs operator.actor_id in the
config: the export is recorded in the audit chain under that identity, with the
window and the filters and without any value. If the database cannot answer, the
command fails and prints no report.`,
		Example: "  kfactory metrics learning --from 2026-11-01T00:00:00Z --to 2026-12-01T00:00:00Z",
		RunE: func(cmd *cobra.Command, _ []string) error {
			started := time.Now()
			err := runMetricsLearning(cmd, g, f)
			result := "ok"
			var bad *learningmetrics.InvalidError
			switch {
			case errors.As(err, &bad):
				result = "invalid"
			case err != nil:
				result = "unavailable"
			}
			telemetry.LearningReports.Inc("cli", result)
			if err == nil {
				telemetry.LearningReportSeconds.Observe(time.Since(started).Seconds(), "cli")
			}
			return err
		},
	}
	cmd.Flags().StringVar(&f.from, "from", "", "start of the window, inclusive, RFC 3339 (default: 30 days before --to)")
	cmd.Flags().StringVar(&f.to, "to", "", "end of the window, exclusive, RFC 3339 (default: now)")
	cmd.Flags().StringVar(&f.taskKind, "task-kind", "", "only runs and gaps of this exact task kind (unknown selects those without one)")
	cmd.Flags().StringVar(&f.release, "release", "", "only runs that recorded this exact revision, and replay of this release")
	enumFlag(cmd, &f.breakdown, "breakdown", "", "split run-based metrics, hiding small groups", "task_kind", "release")
	reportFormatFlag(cmd, &f.format)
	return cmd
}

func runMetricsLearning(cmd *cobra.Command, g *globals, f metricsFlags) error {
	params, err := learningmetrics.ParseParams(f.from, f.to, f.taskKind, f.release, f.breakdown, metricsClock())
	if err != nil {
		return asUsage(err)
	}
	cfg, err := g.bound()
	if err != nil {
		return err
	}
	if cfg.Operator.ActorID == "" {
		return errors.New("reading metrics is audited: set operator.actor_id in the config")
	}
	if cfg.DatabaseURL == "" {
		return errNoDatabase
	}
	db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
	if err != nil {
		return errors.New("the database is unavailable")
	}
	defer db.Close()
	svc := learningmetrics.New(db, cfg.Workspace.ID, cfg.Metrics)
	svc.Now = metricsClock
	report, err := svc.Compute(cmd.Context(), params)
	if err != nil {
		return err
	}
	out, err := learningmetrics.Render(report, f.format)
	if err != nil {
		return err
	}
	if err := svc.RecordAccess(cmd.Context(), cfg.Operator.ActorID, "cli", f.format, report); err != nil {
		return err
	}
	_, err = cmd.OutOrStdout().Write(out)
	return err
}
