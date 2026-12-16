// Command kfactory is the operator CLI.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/spf13/cobra"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := newRoot().ExecuteContext(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "kfactory",
		Short: "Operate the Agent Knowledge Factory",
		// config.Load honours AKF_DEV for every command, as in factoryd and the worker.
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			if config.Truthy(os.Getenv("AKF_DEV")) {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning: AKF_DEV is enabled; development tokens are accepted and safety checks are relaxed. Do not use it in production.")
			}
		},
	}
	// A runtime error is the message alone: cobra's usage text would bury it.
	// main prints the error once. A flag mistake still points at --help.
	root.SilenceUsage = true
	root.SilenceErrors = true
	root.SetFlagErrorFunc(func(c *cobra.Command, err error) error {
		return fmt.Errorf("%w\nrun '%s --help' for usage", err, c.CommandPath())
	})
	root.AddCommand(newVersion(), newInit(), newPreflight(), newValidate(), newSearch(), newExplain(), newIndexCmd(), newGaps(), newTraces(), newExperience(), newLearning(), newFeedback(), newSources(), newCurate(), newEval(), newRetain(), newExport(), newAudit(), newPublication(), newKnowledge(), newMetrics(), newImport(), newErasure(), newLegalHold(), newJobs())
	return root
}

func newVersion() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the factory version",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), buildinfo.Version)
		},
	}
}

func newInit() *cobra.Command {
	var configPath string
	var workspaceID string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create a workspace using the installer database connection",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if configPath == "" {
				configPath = os.Getenv("AKF_CONFIG")
			}
			cfg, err := runtime.LoadConfig(configPath, os.Getenv)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if err := audit.Setup(audit.KeyConfig(cfg.Audit), os.Getenv); err != nil {
				return fmt.Errorf("audit key: %w", err)
			}
			for _, warning := range cfg.Warnings {
				slog.Warn(warning)
			}
			id := workspaceID
			if id == "" {
				id = cfg.Workspace.ID
			}
			if err := domain.ValidateWorkspaceID(id); err != nil {
				return err
			}
			dsn := cfg.InstallerDatabaseURL
			if dsn == "" {
				dsn = cfg.DatabaseURL
			}
			if dsn == "" {
				return errors.New("set AKF_INSTALLER_DATABASE_URL")
			}
			ctx := cmd.Context()
			db, err := postgres.OpenInstaller(ctx, dsn)
			if err != nil {
				return fmt.Errorf("open database: %w", err)
			}
			defer db.Close()
			if cfg.Database.Preflight {
				// Before migrating: the server version, the extensions the
				// server offers and the text-search configuration.
				if err := runtime.RequireDatabasePreflight(ctx, db, os.Getenv, nil); err != nil {
					return err
				}
			}
			if err := db.Migrate(ctx, migrations.Files); err != nil {
				return fmt.Errorf("migrate: %w", err)
			}
			// factoryd does the same on start when it migrates with a separate
			// installer role. A deployment that sets AKF_MIGRATE_ON_START=0
			// relies on init for the runtime grants.
			if cfg.InstallerDatabaseURL != "" {
				if err := db.GrantAppRole(ctx, "akf_app"); err != nil {
					return fmt.Errorf("grant app role: %w", err)
				}
			}
			if cfg.Database.Preflight {
				// After migrating: the extensions are installed and every
				// migration this build ships is applied unchanged.
				if err := runtime.RequireDatabasePreflight(ctx, db, os.Getenv, migrations.Files); err != nil {
					return err
				}
			}
			display := cfg.Workspace.DisplayName
			if display == "" {
				display = id
			}
			repo := cfg.Workspace.KnowledgeRepo
			if cfg.Workspace.KnowledgeOwner != "" && repo != "" {
				repo = cfg.Workspace.KnowledgeOwner + "/" + repo
			}
			if repo == "" {
				repo = "knowledge-" + id
			}
			created, changed, err := db.EnsureWorkspace(ctx, postgres.Workspace{
				ID:            id,
				DisplayName:   display,
				KnowledgeRepo: repo,
				KnowledgeRoot: cfg.Workspace.KnowledgeRoot,
				RetentionDays: cfg.Workspace.RetentionDays,
			})
			if err != nil {
				return fmt.Errorf("ensure workspace: %w", err)
			}
			if !created {
				if len(changed) > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "workspace %s already initialized; updated %s\n", id, strings.Join(changed, ", "))
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "workspace %s already initialized\n", id)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "initialized workspace %s\n", id)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspaceID, "workspace", "", "workspace id")
	return cmd
}
