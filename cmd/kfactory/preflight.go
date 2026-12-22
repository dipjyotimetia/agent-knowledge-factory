package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/spf13/cobra"
)

// newPreflight checks a database against the supported baseline without
// changing it. It runs whatever AKF_DB_PREFLIGHT says, so an operator or a
// one-off job can check a database before pointing a deployment at it.
func newPreflight(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Check the database against the supported baseline without changing it",
		Long: `Checks the installer connection (AKF_INSTALLER_DATABASE_URL), when set,
for PostgreSQL 17 to 19, pgvector 0.8.7 or later, pg_trgm, the text-search
configuration and every migration this build ships. Checks the runtime
connection (AKF_DATABASE_URL), when set, for the same server baseline, a role
that is not a superuser, does not bypass row-level security and is not the
operator, and forced row-level security on every workspace table. Reads only.
Exits with code 1 when a check fails.`,
		Example: "  AKF_INSTALLER_DATABASE_URL=postgres://... kfactory preflight",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.load()
			if err != nil {
				return err
			}
			if cfg.InstallerDatabaseURL == "" && cfg.DatabaseURL == "" {
				return errors.New("set AKF_INSTALLER_DATABASE_URL, AKF_DATABASE_URL or both")
			}
			ctx := cmd.Context()
			var failed []string
			checks := []preflightCheck{}
			run := func(label, dsn string, open func() (*postgres.DB, error), opts postgres.PreflightOptions) error {
				if dsn == "" {
					return nil
				}
				db, err := open()
				if err != nil {
					// The connection error can carry the host; never the URL. It is
					// a failed check, so the other connection is still reported.
					checks = append(checks, preflightCheck{label, "connection", false, err.Error()})
					failed = append(failed, label)
					return nil
				}
				defer db.Close()
				report, err := db.Preflight(ctx, opts)
				if err != nil {
					return fmt.Errorf("%s: %w", label, err)
				}
				for _, c := range report.Checks {
					checks = append(checks, preflightCheck{label, c.Name, c.OK, c.Detail})
				}
				if report.Err() != nil {
					failed = append(failed, label)
				}
				return nil
			}
			installerOpts, err := runtime.PreflightOptions(os.Getenv, migrations.Files)
			if err != nil {
				return err
			}
			if err := run("installer", cfg.InstallerDatabaseURL, func() (*postgres.DB, error) {
				return postgres.OpenInstaller(ctx, cfg.InstallerDatabaseURL)
			}, installerOpts); err != nil {
				return err
			}
			runtimeOpts := installerOpts
			runtimeOpts.Migrations = nil
			if err := run("runtime", cfg.DatabaseURL, func() (*postgres.DB, error) {
				return postgres.Open(ctx, cfg.DatabaseURL)
			}, runtimeOpts); err != nil {
				return err
			}
			err = emit(cmd, format, map[string]any{"ok": len(failed) == 0, "checks": checks}, func(w io.Writer) error {
				for _, c := range checks {
					status := "ok"
					if !c.OK {
						status = "FAIL"
					}
					fmt.Fprintf(w, "%-4s  %-9s %-19s %s\n", status, c.Connection, c.Name, c.Detail)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if len(failed) > 0 {
				return fmt.Errorf("database preflight failed for the %s connection", strings.Join(failed, " and "))
			}
			return nil
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

type preflightCheck struct {
	Connection string `json:"connection"`
	Name       string `json:"name"`
	OK         bool   `json:"ok"`
	Detail     string `json:"detail"`
}
