package main

import (
	"context"
	"log/slog"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/cliutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/notify"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
)

// reviewEscalation is the review SLA from config review.*. Load has already
// validated it; the zero value is off.
func reviewEscalation(cfg config.Config) workflows.ReviewEscalation {
	after, err := cfg.Review.Escalation()
	if err != nil || after <= 0 {
		return workflows.ReviewEscalation{}
	}
	return workflows.ReviewEscalation{After: after, Reviewers: cfg.Review.Reviewers, TeamReviewers: cfg.Review.TeamReviewers}
}

// startNotifications starts the release notification delivery loop when
// notifications are configured. It does nothing otherwise.
func startNotifications(ctx context.Context, log *slog.Logger, cfg config.Config, db *postgres.DB, background *cliutil.Supervisor, getenv func(string) string) error {
	if !cfg.Notifications.Enabled() {
		return nil
	}
	deliverer, err := notify.New(db, cfg.Workspace.ID, cfg.Notifications, getenv)
	if err != nil {
		return err
	}
	deliverer.Log = log
	log.Info("release notifications", "webhooks", len(deliverer.Subscribers))
	background.Go(ctx, telemetry.LoopNotifications, deliverer.Run)
	return nil
}
