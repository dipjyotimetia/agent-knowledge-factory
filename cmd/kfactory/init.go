package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/spf13/cobra"
)

func newInit(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Install or upgrade the schema and create the workspace",
		Long: `Apply the database migrations this build ships with the installer connection
(AKF_INSTALLER_DATABASE_URL), grant the runtime role its privileges and create
the workspace. It is safe to run again: on an existing workspace it applies a
changed display name and retention window, and nothing else.`,
		Example: `  kfactory init --config config.yaml
  kfactory init --config config.yaml --workspace payments`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			for _, warning := range cfg.Warnings {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning:", warning)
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
			return emit(cmd, format, map[string]any{"workspace": id, "created": created, "updated": append([]string{}, changed...)}, func(w io.Writer) error {
				switch {
				case created:
					fmt.Fprintf(w, "initialized workspace %s\n", id)
				case len(changed) > 0:
					fmt.Fprintf(w, "workspace %s already initialized; updated %s\n", id, strings.Join(changed, ", "))
				default:
					fmt.Fprintf(w, "workspace %s already initialized\n", id)
				}
				return nil
			})
		},
	}
	formatFlag(cmd, &format)
	return cmd
}
