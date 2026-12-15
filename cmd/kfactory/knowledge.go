package main

import (
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

type knowledgeFlags struct {
	configPath, workspace, status, after, reason, uri string
	limit                                             int
	yes                                               bool
}

func newKnowledge() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "knowledge",
		Short: "Operate knowledge lifecycle: item states, conflicts, review tasks and withdrawal",
		Long: `Knowledge lifecycle (KF-33) commands print metadata only: URIs, states, reason codes,
owners and counts, never item text or source content. scan reads the active
release, records claims and conflicts and runs the review scheduler. withdraw,
and the acknowledge actions, are operator actions: they use operator.actor_id and
the akf_operator database role (AKF_OPERATOR_DATABASE_URL). Nothing here writes
to Git, opens a pull request or merges one. A withdrawal is lifted only by a
reviewed remediation release. See docs/runbooks/knowledge-lifecycle.md.`,
	}
	cmd.AddCommand(newKnowledgeLifecycle(), newKnowledgeConflicts(), newKnowledgeReviewDue(), newKnowledgeWithdraw(), newKnowledgeScan(), newKnowledgeProbe())
	return cmd
}

func (f *knowledgeFlags) common(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.configPath, "config", "", "trusted workspace config file")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "must match workspace.workspace_id in the config")
}

func (f *knowledgeFlags) open(cmd *cobra.Command, operator bool) (config.Config, governance.Store, *postgres.DB, error) {
	cfg, id, err := loadOps(f.configPath, f.workspace)
	if err != nil {
		return cfg, governance.Store{}, nil, err
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return cfg, governance.Store{}, nil, errors.New("the workspace must be named in the config and match --workspace")
	}
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return cfg, governance.Store{}, nil, err
	}
	dsn := cfg.DatabaseURL
	if operator {
		if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
			return cfg, governance.Store{}, nil, errors.New("this action needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
		}
		dsn = cfg.Operator.DatabaseURL
	}
	if dsn == "" {
		return cfg, governance.Store{}, nil, errors.New("a database connection is not configured")
	}
	db, err := postgres.Open(cmd.Context(), dsn)
	if err != nil {
		return cfg, governance.Store{}, nil, err
	}
	store, err := runtime.NewGovernance(cfg, db)
	if err != nil {
		db.Close()
		return cfg, governance.Store{}, nil, err
	}
	return cfg, store, db, nil
}

func friendlyKnowledge(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, governance.ErrNoRelease):
		return errors.New("the workspace has no active release")
	case errors.Is(err, governance.ErrOperatorRequired):
		return errors.New("this action requires the akf_operator database role")
	case errors.Is(err, governance.ErrUnknownItem):
		return errors.New("no release of this workspace has that knowledge URI")
	case errors.Is(err, governance.ErrInvalid):
		return errors.New("invalid input: the URI must be a kb:// URI, the reason a lowercase code and the id a UUID")
	case errors.Is(err, governance.ErrNotFound):
		return errors.New("not found")
	case errors.Is(err, governance.ErrStale):
		return errors.New("the active release changed during the scan; run it again")
	}
	return errors.New("knowledge lifecycle operation failed")
}

func newKnowledgeScan() *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "scan", Args: cobra.NoArgs,
		Short: "Scan the active release for claims and conflicts and run the review scheduler",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			scan, err := store.Scan(cmd.Context())
			if err != nil {
				return friendlyKnowledge(err)
			}
			sched, err := store.Schedule(cmd.Context())
			if err != nil {
				return friendlyKnowledge(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"scan": scan, "schedule": sched})
		},
	}
	f.common(cmd)
	return cmd
}

func newKnowledgeLifecycle() *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "lifecycle", Args: cobra.NoArgs,
		Short: "List the lifecycle state of the active release's items, with counts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			items, err := store.Items(cmd.Context(), f.after, f.limit)
			if err != nil {
				return friendlyKnowledge(err)
			}
			if items == nil {
				items = []governance.ItemState{}
			}
			metrics, err := store.Metrics(cmd.Context())
			if err != nil {
				return friendlyKnowledge(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"items": items, "metrics": metrics})
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.after, "after", "", "list after this URI")
	cmd.Flags().IntVar(&f.limit, "limit", 50, "page size, at most 100")
	return cmd
}

func newKnowledgeConflicts() *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "conflicts", Args: cobra.NoArgs,
		Short: "List claim conflicts: entity, predicate, resolution and owners (no claim values)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			list, err := store.Conflicts(cmd.Context(), f.status, f.after, f.limit)
			if err != nil {
				return friendlyKnowledge(err)
			}
			if list == nil {
				list = []governance.ConflictView{}
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"conflicts": list})
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.status, "status", "", "open, acknowledged or resolved")
	cmd.Flags().StringVar(&f.after, "after", "", "list after this conflict id")
	cmd.Flags().IntVar(&f.limit, "limit", 50, "page size, at most 100")
	ack := &cobra.Command{
		Use: "acknowledge ID", Args: cobra.ExactArgs(1),
		Short: "Record that the owner has seen a conflict. It resolves nothing",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, store, db, err := f.open(cmd, true)
			if err != nil {
				return err
			}
			defer db.Close()
			if err = confirm(cmd, cfg.Workspace.ID, "acknowledging conflict "+args[0], f.yes); err != nil {
				return err
			}
			if err := store.Acknowledge(cmd.Context(), "conflict", args[0], cfg.Operator.ActorID); err != nil {
				return friendlyKnowledge(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"acknowledged": args[0]})
		},
	}
	f.common(ack)
	ack.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	cmd.AddCommand(ack)
	return cmd
}

func newKnowledgeReviewDue() *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "review-due", Args: cobra.NoArgs,
		Short: "List open review tasks: items due for review within the lead time, and overdue items",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := f.open(cmd, false)
			if err != nil {
				return err
			}
			defer db.Close()
			tasks, err := store.ReviewTasks(cmd.Context(), f.after, f.limit)
			if err != nil {
				return friendlyKnowledge(err)
			}
			if tasks == nil {
				tasks = []governance.TaskView{}
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"tasks": tasks})
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.after, "after", "", "list after this task id")
	cmd.Flags().IntVar(&f.limit, "limit", 50, "page size, at most 100")
	ack := &cobra.Command{
		Use: "acknowledge ID", Args: cobra.ExactArgs(1),
		Short: "Record that a person has taken a review task. The task closes only when a release shows the review",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, store, db, err := f.open(cmd, true)
			if err != nil {
				return err
			}
			defer db.Close()
			if err = confirm(cmd, cfg.Workspace.ID, "acknowledging review task "+args[0], f.yes); err != nil {
				return err
			}
			if err := store.Acknowledge(cmd.Context(), "task", args[0], cfg.Operator.ActorID); err != nil {
				return friendlyKnowledge(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"acknowledged": args[0]})
		},
	}
	f.common(ack)
	ack.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	cmd.AddCommand(ack)
	return cmd
}

func newKnowledgeWithdraw() *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "withdraw", Args: cobra.NoArgs,
		Short: "Withdraw one knowledge item from every read until a reviewed remediation release",
		Long: `withdraw denies the URI immediately in search, get, MCP, the curator's pinned tree
and every historical or baseline read, and advances the publication generation so
a staged promotion fails. A rollback to a release that carries the item is
refused. It is lifted only when a promoted release changes the item's text. There
is no command that clears it. It does not write to Git.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, store, db, err := f.open(cmd, true)
			if err != nil {
				return err
			}
			defer db.Close()
			if err = confirm(cmd, cfg.Workspace.ID, "withdrawing "+f.uri, f.yes); err != nil {
				return err
			}
			res, err := store.Withdraw(cmd.Context(), governance.WithdrawRequest{URI: f.uri, Reason: f.reason, Actor: cfg.Operator.ActorID})
			if err != nil {
				return friendlyKnowledge(err)
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.uri, "uri", "", "knowledge URI (kb://...)")
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code (lowercase letters, digits, hyphens)")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	_ = cmd.MarkFlagRequired("uri")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}
