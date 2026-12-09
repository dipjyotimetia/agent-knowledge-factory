package main

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

// osLookup reads the process environment. Credentials are resolved from it
// only when a connector is built.
var osLookup = os.Getenv

type sourcesFlags struct {
	configPath, workspace, source, location, reason string
	force, yes                                      bool
}

func newSources() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sources",
		Short: "Operate incremental source connectors: sync, status, list, revoke and restore",
		Long: `Sources are read-only evidence connectors (GitHub, Notion, Slack). sync pulls
changes into immutable snapshots under a request budget. status and list print
metadata only: no content, URL, cursor or credential. revoke and restore are
operator actions: they use operator.actor_id and the akf_operator database role
(AKF_OPERATOR_DATABASE_URL), needs a reason code and needs --yes or an
interactive confirmation. See docs/runbooks/sources.md.`,
	}
	cmd.AddCommand(newSourcesSync(), newSourcesStatus(), newSourcesList(), newSourcesRevoke(), newSourcesRestore())
	return cmd
}

func (f *sourcesFlags) common(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.configPath, "config", "", "trusted workspace config file")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "must match workspace.workspace_id in the config")
}

func (f *sourcesFlags) open(cmd *cobra.Command, operator bool) (config.Config, *postgres.DB, error) {
	cfg, id, err := loadOps(f.configPath, f.workspace)
	if err != nil {
		return cfg, nil, err
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return cfg, nil, errors.New("the workspace must be named in the config and match --workspace")
	}
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return cfg, nil, err
	}
	dsn := cfg.DatabaseURL
	if operator {
		if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
			return cfg, nil, errors.New("revocation needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
		}
		dsn = cfg.Operator.DatabaseURL
	}
	if dsn == "" {
		return cfg, nil, errors.New("a database connection is not configured")
	}
	db, err := postgres.Open(cmd.Context(), dsn)
	return cfg, db, err
}

func newSourcesSync() *cobra.Command {
	var f sourcesFlags
	cmd := &cobra.Command{
		Use: "sync", Args: cobra.NoArgs,
		Short: "Reconcile the source registry and sync one or every configured source",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			syncer := runtime.NewSyncer(cfg, db, osLookup)
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Minute)
			defer cancel()
			var results []sources.Result
			if f.source != "" {
				if _, err := syncer.Reconcile(ctx, cfg.Sources); err != nil {
					return err
				}
				res, err := syncer.SyncSource(ctx, f.source, "operator")
				if err != nil {
					return friendlySources(err)
				}
				results = []sources.Result{res}
			} else if results, err = syncer.SyncAll(ctx, "operator", f.force); err != nil {
				return friendlySources(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"results": results})
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.source, "source", "", "sync only this source id")
	cmd.Flags().BoolVar(&f.force, "force", false, "ignore each source's poll interval")
	return cmd
}

func newSourcesStatus() *cobra.Command {
	var f sourcesFlags
	cmd := &cobra.Command{
		Use: "status", Args: cobra.NoArgs,
		Short: "Print sync lag, errors, access state and revocation counts (metadata only)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			list, err := sources.Store{DB: db, Workspace: cfg.Workspace.ID}.Status(cmd.Context())
			if err != nil {
				return err
			}
			if list == nil {
				list = []sources.Status{}
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"sources": list})
		},
	}
	f.common(cmd)
	return cmd
}

func newSourcesList() *cobra.Command {
	var f sourcesFlags
	cmd := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Short: "List registered sources: id, provider, mode, classification and shareability",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			list, err := sources.Store{DB: db, Workspace: cfg.Workspace.ID}.Status(cmd.Context())
			if err != nil {
				return err
			}
			type row struct {
				SourceID       string `json:"source_id"`
				Provider       string `json:"provider"`
				Mode           string `json:"mode"`
				Classification string `json:"classification"`
				Shareable      bool   `json:"workspace_shareable"`
				Allowed        bool   `json:"allowed"`
				Retired        bool   `json:"retired"`
			}
			rows := []row{}
			for _, s := range list {
				rows = append(rows, row{s.SourceID, s.Provider, s.Mode, s.Classification, s.Shareable, s.Allowed, s.Retired})
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"sources": rows})
		},
	}
	f.common(cmd)
	return cmd
}

func newSourcesRevoke() *cobra.Command {
	var f sourcesFlags
	cmd := &cobra.Command{
		Use: "revoke", Args: cobra.NoArgs,
		Short: "Withdraw a source (or one object) from sharing and purge its retained bodies",
		Long: `revoke denies a source immediately: the next read of an item that cites it is
withdrawn, the publication generation advances so staged promotions fail, and
if the active release's links are incomplete the workspace is held and retrieval
is disabled. It does not write to Git. Remediation is a reviewed removal or an
authorised source, then "kfactory publication resume".`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := f.open(cmd, true)
			if err != nil {
				return err
			}
			defer db.Close()
			if f.source == "" {
				return errors.New("--source is required")
			}
			if err = confirm(cmd, cfg.Workspace.ID, "revoking source "+f.source, f.yes); err != nil {
				return err
			}
			res, err := sources.Store{DB: db, Workspace: cfg.Workspace.ID}.Revoke(cmd.Context(), sources.RevokeRequest{
				SourceID: f.source, Location: f.location, Kind: sources.KindOperator, Reason: f.reason, Actor: cfg.Operator.ActorID, Purge: true})
			if err != nil {
				return friendlySources(err)
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.source, "source", "", "source id")
	cmd.Flags().StringVar(&f.location, "location", "", "revoke only this object location")
	cmd.Flags().StringVar(&f.reason, "reason", "operator-revoked", "stable reason code (lowercase letters, digits, hyphens)")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	return cmd
}

func newSourcesRestore() *cobra.Command {
	var f sourcesFlags
	cmd := &cobra.Command{
		Use: "restore", Args: cobra.NoArgs,
		Short: "Clear a whole-source operator revocation",
		Long: `restore clears a whole-source revocation that an operator recorded. It does not
allow the source: the access state becomes unknown, which still denies, and the
source is shared again only after the next sync's provider check (or an
attestation) succeeds. It does not lift a publication hold, restore purged
bodies or un-revoke object links. A source denied automatically by the provider
is not operator-held and is refused.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := f.open(cmd, true)
			if err != nil {
				return err
			}
			defer db.Close()
			if f.source == "" {
				return errors.New("--source is required")
			}
			if err = confirm(cmd, cfg.Workspace.ID, "restoring source "+f.source, f.yes); err != nil {
				return err
			}
			err = sources.Store{DB: db, Workspace: cfg.Workspace.ID}.Restore(cmd.Context(), sources.RestoreRequest{
				SourceID: f.source, Reason: f.reason, Actor: cfg.Operator.ActorID})
			if err != nil {
				return friendlySources(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"source_id": f.source, "state": "unknown"})
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.source, "source", "", "source id")
	cmd.Flags().StringVar(&f.reason, "reason", "operator-restored", "stable reason code (lowercase letters, digits, hyphens)")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	return cmd
}

func friendlySources(err error) error {
	switch {
	case errors.Is(err, sources.ErrUnknownSource):
		return errors.New("that source is not registered; run `kfactory sources sync` first")
	case errors.Is(err, sources.ErrNotOperatorRevoked):
		return errors.New("that source has no operator revocation to restore")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("source sync timed out")
	}
	return errors.New("source operation failed")
}
