package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
)

func newRetain(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "retain",
		Short: "Delete operational rows older than the workspace retention window",
		Long: `Run one retention pass now: delete query logs, source snapshots and expired
experience content older than the workspace's retention window. The worker does
the same on a schedule. Audit rows are kept, and nothing is deleted while the
workspace is under a legal hold.`,
		Example: "  kfactory retain",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			svc, err := openIndex(ctx, cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			svc.DB.Retention = runtime.RetentionPolicy(cfg.Retention)
			if err := svc.DB.EnforceRetention(ctx, id, postgres.RetentionOptions{}); err != nil {
				return fmt.Errorf("enforce retention: %w", err)
			}
			hold, err := svc.DB.GetLegalHold(ctx, id)
			suspended := false
			switch {
			case errors.Is(err, postgres.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
				// No workspace row means no hold to report.
			case err != nil:
				return fmt.Errorf("read legal hold: %w", err)
			case hold.Active:
				suspended = true
			}
			return emit(cmd, format, map[string]any{"workspace": id, "applied": !suspended, "legal_hold": suspended}, func(w io.Writer) error {
				if suspended {
					_, err := fmt.Fprintln(w, "retention suspended: the workspace is under a legal hold")
					return err
				}
				_, err := fmt.Fprintln(w, "retention applied")
				return err
			})
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

func newExport(g *globals) *cobra.Command {
	var out string
	cmd := &cobra.Command{
		Use:     "export",
		Short:   "Write the workspace's gap metadata as JSON, without snapshot bodies",
		Example: "  kfactory export --out gaps.json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			svc, err := openIndex(cmd.Context(), cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			raw, err := svc.DB.Export(cmd.Context(), id)
			if err != nil {
				return fmt.Errorf("export: %w", err)
			}
			return writeReport(cmd, out, raw)
		},
	}
	fileFlag(cmd, &out, "out", "write to this file instead of standard output")
	return cmd
}
