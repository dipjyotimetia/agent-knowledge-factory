package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

type feedbackFlags struct {
	configPath, workspace                            string
	kind, scope, scopeID, status, authority, channel string
	disposition, uri, run, cursor                    string
	reason, note, until, owner                       string
	limit, pages                                     int
	attest, yes                                      bool
}

func newFeedback() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "feedback",
		Short: "Review, classify and dismiss human feedback (observations, never evidence)",
		Long: `Feedback is an observation about published knowledge. It is never evidence, a
credential or a source of authority. list and show use the application database
role. classify and dismiss are audited operator actions: they use
operator.actor_id from the trusted config and need a reason code. A
classification or attestation is a lead for the curator and is not Git merge
authority. ingest stores correction text from experience events as feedback.`,
	}
	cmd.AddCommand(newFeedbackList(), newFeedbackShow(), newFeedbackClassify(), newFeedbackDismiss(), newFeedbackIngest())
	return cmd
}

func (f *feedbackFlags) common(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.configPath, "config", "", "trusted workspace config file")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "must match workspace.workspace_id in the config")
}

func (f *feedbackFlags) store(cmd *cobra.Command) (feedback.Store, string, string, func(), error) {
	cfg, id, err := loadOps(f.configPath, f.workspace)
	if err != nil {
		return feedback.Store{}, "", "", nil, err
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return feedback.Store{}, "", "", nil, errors.New("the workspace must be named in the config and match --workspace")
	}
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return feedback.Store{}, "", "", nil, err
	}
	if cfg.DatabaseURL == "" {
		return feedback.Store{}, "", "", nil, errors.New("a database connection is not configured")
	}
	db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
	if err != nil {
		return feedback.Store{}, "", "", nil, err
	}
	return feedback.Store{DB: db}, id, cfg.Operator.ActorID, db.Close, nil
}

func (f *feedbackFlags) operator(cmd *cobra.Command) (feedback.Store, feedback.Reviewer, func(), error) {
	store, ws, actor, closeDB, err := f.store(cmd)
	if err != nil {
		return store, feedback.Reviewer{}, nil, err
	}
	if actor == "" {
		closeDB()
		return store, feedback.Reviewer{}, nil, errors.New("this action needs operator.actor_id in the config: there is no default reviewer")
	}
	return store, feedback.Reviewer{WorkspaceID: ws, ActorID: actor, Role: feedback.RoleOperator}, closeDB, nil
}

func newFeedbackList() *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Short: "List feedback with its classification and dispositions, 100 per page",
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, ws, _, closeDB, err := f.store(cmd)
			if err != nil {
				return err
			}
			defer closeDB()
			filter := feedback.Filter{Kind: feedback.Kind(f.kind), Scope: feedback.Scope(f.scope), Status: feedback.Status(f.status),
				Authority: feedback.Authority(f.authority), Channel: feedback.Channel(f.channel), Disposition: feedback.Disposition(f.disposition),
				URI: f.uri, RunID: f.run}
			after, err := experience.ParseCursor(f.cursor)
			if err != nil {
				return errors.New("invalid cursor")
			}
			records, err := store.List(cmd.Context(), ws, filter, after, f.limit)
			if err != nil {
				return err
			}
			if records == nil {
				records = []feedback.Record{}
			}
			body := map[string]any{"feedback": records}
			if len(records) > 0 && len(records) == clamp(f.limit) {
				body["next_cursor"] = feedback.RecordCursor(records[len(records)-1]).String()
			}
			return printJSON(cmd.OutOrStdout(), body)
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.kind, "kind", "", "classification kind")
	cmd.Flags().StringVar(&f.scope, "scope", "", "task, actor, team or workspace")
	cmd.Flags().StringVar(&f.status, "status", "", "new, classified, linked, dismissed or expired")
	cmd.Flags().StringVar(&f.authority, "authority", "", "unverified, reviewer-attested or source-backed")
	cmd.Flags().StringVar(&f.channel, "channel", "", "mcp, http, experience, pr-diff, reviewer or legacy")
	cmd.Flags().StringVar(&f.disposition, "disposition", "", "considered, cited, merged, rejected, superseded or duplicate")
	cmd.Flags().StringVar(&f.uri, "knowledge-uri", "", "exact knowledge URI")
	cmd.Flags().StringVar(&f.run, "run", "", "run ID")
	cmd.Flags().StringVar(&f.cursor, "cursor", "", "next_cursor from a previous page")
	cmd.Flags().IntVar(&f.limit, "limit", 100, "page size, at most 100")
	return cmd
}

func newFeedbackShow() *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "show <feedback-id>", Args: cobra.ExactArgs(1),
		Short: "Show one feedback, its classification and its proposal links",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, ws, _, closeDB, err := f.store(cmd)
			if err != nil {
				return err
			}
			defer closeDB()
			rec, err := store.Get(cmd.Context(), ws, args[0])
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), rec)
		},
	}
	f.common(cmd)
	return cmd
}

func decisionError(err error) error {
	var input *feedback.InputError
	switch {
	case errors.As(err, &input):
		return fmt.Errorf("rejected: %s", input.Code)
	case errors.Is(err, feedback.ErrNotFound):
		return errors.New("feedback not found")
	}
	return err
}

func newFeedbackClassify() *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "classify <feedback-id>", Args: cobra.ExactArgs(1),
		Short: "Record a classification, optionally an attestation (operator)",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, who, closeDB, err := f.operator(cmd)
			if err != nil {
				return err
			}
			defer closeDB()
			if err := confirm(cmd, who.WorkspaceID, "classification of feedback "+args[0], f.yes); err != nil {
				return err
			}
			d := feedback.Decision{Kind: feedback.Kind(f.kind), Scope: feedback.Scope(f.scope), ScopeID: f.scopeID, Attest: f.attest,
				ReasonCode: f.reason, Note: f.note, PolicyOwner: f.owner}
			if f.until != "" {
				until, err := time.Parse(time.RFC3339, f.until)
				if err != nil {
					return errors.New("--valid-until must be RFC 3339")
				}
				until = until.UTC()
				d.ValidUntil = &until
			}
			rec, err := store.Decide(cmd.Context(), who, args[0], d)
			if err != nil {
				return decisionError(err)
			}
			return printJSON(cmd.OutOrStdout(), rec)
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.kind, "kind", "", "classification kind")
	cmd.Flags().StringVar(&f.scope, "scope", "", "task, actor, team or workspace")
	cmd.Flags().StringVar(&f.scopeID, "scope-id", "", "team or task id when the scope needs one")
	cmd.Flags().StringVar(&f.until, "valid-until", "", "RFC 3339 expiry. A temporary exception needs one")
	cmd.Flags().StringVar(&f.owner, "policy-owner", "", "named owner of a temporary exception")
	cmd.Flags().BoolVar(&f.attest, "attest", false, "record reviewer-attested authority. A lead, not publication authority")
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code, for example workspace-shareable")
	cmd.Flags().StringVar(&f.note, "note", "", "optional note, at most 200 bytes, never a secret")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	_ = cmd.MarkFlagRequired("kind")
	_ = cmd.MarkFlagRequired("scope")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func newFeedbackDismiss() *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "dismiss <feedback-id>", Args: cobra.ExactArgs(1),
		Short: "Dismiss feedback so it is never offered again (operator)",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, who, closeDB, err := f.operator(cmd)
			if err != nil {
				return err
			}
			defer closeDB()
			if err := confirm(cmd, who.WorkspaceID, "dismissal of feedback "+args[0], f.yes); err != nil {
				return err
			}
			rec, err := store.Dismiss(cmd.Context(), who, args[0], f.reason, f.note)
			if err != nil {
				return decisionError(err)
			}
			return printJSON(cmd.OutOrStdout(), rec)
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code")
	cmd.Flags().StringVar(&f.note, "note", "", "optional note, at most 200 bytes, never a secret")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func newFeedbackIngest() *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "ingest", Args: cobra.NoArgs,
		Short: "Store correction text from experience events as feedback (idempotent)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, ws, _, closeDB, err := f.store(cmd)
			if err != nil {
				return err
			}
			defer closeDB()
			res, err := store.Sync(cmd.Context(), experience.Store{DB: store.DB}, ws, f.pages)
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}
	f.common(cmd)
	cmd.Flags().IntVar(&f.pages, "pages", 10, "pages of 100 events to read, at most 50")
	return cmd
}
