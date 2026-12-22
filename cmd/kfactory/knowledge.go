package main

import (
	"errors"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

type knowledgeFlags struct {
	status, after, reason, uri, format string
	limit                              int
	yes                                bool
}

func newKnowledge(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "knowledge",
		Short: "Operate knowledge lifecycle: item states, conflicts, review tasks and withdrawal",
		Long: `Knowledge lifecycle commands print metadata only: URIs, states, reason codes,
owners and counts, never item text or source content. scan reads the active
release, records claims and conflicts and runs the review scheduler. withdraw,
and the acknowledge actions, are operator actions: they use operator.actor_id and
the akf_operator database role (AKF_OPERATOR_DATABASE_URL). Nothing here writes
to Git, opens a pull request or merges one. A withdrawal is lifted only by a
reviewed remediation release. See docs/runbooks/knowledge-lifecycle.md.`,
	}
	cmd.AddCommand(newKnowledgeLifecycle(g), newKnowledgeConflicts(g), newKnowledgeReviews(g), newKnowledgeWithdraw(g), newKnowledgeScan(g))
	return cmd
}

// openKnowledge opens the lifecycle store with the application role, or as the
// operator after confirming action.
func openKnowledge(cmd *cobra.Command, g *globals, action string, yes bool) (config.Config, governance.Store, *postgres.DB, error) {
	var cfg config.Config
	var db *postgres.DB
	var err error
	if action == "" {
		cfg, db, err = g.app(cmd)
	} else {
		cfg, db, err = g.operatorDB(cmd, action, yes)
	}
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

func newKnowledgeScan(g *globals) *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "scan", Args: cobra.NoArgs,
		Example: `  kfactory knowledge scan`,
		Short:   "Scan the active release for claims and conflicts and run the review scheduler",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := openKnowledge(cmd, g, "", false)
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
			return emit(cmd, f.format, map[string]any{"scan": scan, "schedule": sched}, nil)
		},
	}
	formatFlag(cmd, &f.format)
	return cmd
}

func newKnowledgeLifecycle(g *globals) *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "lifecycle", Args: cobra.NoArgs,
		Example: `  kfactory knowledge lifecycle --limit 100`,
		Short:   "List the lifecycle state of the active release's items, with counts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := openKnowledge(cmd, g, "", false)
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
			return emit(cmd, f.format, map[string]any{"items": items, "metrics": metrics}, nil)
		},
	}
	f.page(cmd, "URI")
	return cmd
}

func newKnowledgeConflicts(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "conflicts", Short: "List and acknowledge claim conflicts"}
	var f knowledgeFlags
	list := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Example: `  kfactory knowledge conflicts list --status open`,
		Short:   "List claim conflicts: entity, predicate, resolution and owners (no claim values)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := openKnowledge(cmd, g, "", false)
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
			return emit(cmd, f.format, map[string]any{"conflicts": list}, nil)
		},
	}
	enumFlag(list, &f.status, "status", "", "only this status", "open", "acknowledged", "resolved")
	f.page(list, "conflict id")
	cmd.AddCommand(list, newAcknowledge(g, "conflict", "conflict", "conflicts",
		"Record that the owner has seen a conflict. It resolves nothing"))
	return cmd
}

func newKnowledgeReviews(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "reviews", Short: "List and acknowledge review tasks"}
	var f knowledgeFlags
	list := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Example: `  kfactory knowledge reviews list`,
		Short:   "List open review tasks: items due for review within the lead time, and overdue items",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, store, db, err := openKnowledge(cmd, g, "", false)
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
			return emit(cmd, f.format, map[string]any{"tasks": tasks}, nil)
		},
	}
	f.page(list, "task id")
	cmd.AddCommand(list, newAcknowledge(g, "task", "review task", "reviews",
		"Record that a person has taken a review task. The task closes only when a release shows the review"))
	return cmd
}

// page adds the flags of a paged list.
func (f *knowledgeFlags) page(cmd *cobra.Command, after string) {
	cmd.Flags().StringVar(&f.after, "after", "", "list after this "+after)
	cmd.Flags().IntVar(&f.limit, "limit", 50, "page size, at most 100")
	formatFlag(cmd, &f.format)
}

// newAcknowledge acknowledges a conflict or a review task, named by the
// store's kind.
func newAcknowledge(g *globals, kind, label, parent, short string) *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "acknowledge <" + strings.ReplaceAll(label, " ", "-") + "-id>", Args: cobra.ExactArgs(1),
		Example: "  kfactory knowledge " + parent + " acknowledge 6a1f0f0c-52c3-4a3c-9f0b-2f9d3f0f8a44",
		Short:   short,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, store, db, err := openKnowledge(cmd, g, "acknowledging "+label+" "+args[0], f.yes)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := store.Acknowledge(cmd.Context(), kind, args[0], cfg.Operator.ActorID); err != nil {
				return friendlyKnowledge(err)
			}
			return emit(cmd, f.format, map[string]any{"acknowledged": args[0]}, nil)
		},
	}
	formatFlag(cmd, &f.format)
	yesFlag(cmd, &f.yes)
	return cmd
}

func newKnowledgeWithdraw(g *globals) *cobra.Command {
	var f knowledgeFlags
	cmd := &cobra.Command{
		Use: "withdraw", Args: cobra.NoArgs,
		Example: `  kfactory knowledge withdraw --uri kb://payments/late-batches --reason incident`,
		Short:   "Withdraw one knowledge item from every read until a reviewed remediation release",
		Long: `withdraw denies the URI immediately in search, get, MCP, the curator's pinned tree
and every historical or baseline read, and advances the publication generation so
a staged promotion fails. A rollback to a release that carries the item is
refused. It is lifted only when a promoted release changes the item's text. There
is no command that clears it. It does not write to Git.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, store, db, err := openKnowledge(cmd, g, "withdrawing "+f.uri, f.yes)
			if err != nil {
				return err
			}
			defer db.Close()
			res, err := store.Withdraw(cmd.Context(), governance.WithdrawRequest{URI: f.uri, Reason: f.reason, Actor: cfg.Operator.ActorID})
			if err != nil {
				return friendlyKnowledge(err)
			}
			return emit(cmd, f.format, res, nil)
		},
	}
	formatFlag(cmd, &f.format)
	cmd.Flags().StringVar(&f.uri, "uri", "", "knowledge URI (kb://...)")
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code (lowercase letters, digits, hyphens)")
	yesFlag(cmd, &f.yes)
	required(cmd, "uri", "reason")
	return cmd
}
