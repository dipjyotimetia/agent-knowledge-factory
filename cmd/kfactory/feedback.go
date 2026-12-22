package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/spf13/cobra"
)

type feedbackFlags struct {
	format                                           string
	kind, scope, scopeID, status, authority, channel string
	disposition, uri, run, cursor                    string
	reason, note, until, owner                       string
	limit, pages                                     int
	attest, yes                                      bool
}

var feedbackKinds = []string{"domain-correction", "procedure-correction", "data-access-correction", "user-preference",
	"task-context", "temporary-exception", "review-comment", "unknown"}

func newFeedback(g *globals) *cobra.Command {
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
	cmd.AddCommand(newFeedbackList(g), newFeedbackShow(g), newFeedbackClassify(g), newFeedbackDismiss(g), newFeedbackIngest(g))
	return cmd
}

func openFeedback(cmd *cobra.Command, g *globals) (feedback.Store, config.Config, error) {
	cfg, db, err := g.app(cmd)
	return feedback.Store{DB: db}, cfg, err
}

// openReviewer confirms action and opens the store for the configured
// operator.
func openReviewer(cmd *cobra.Command, g *globals, action string, yes bool) (feedback.Store, feedback.Reviewer, error) {
	cfg, err := g.bound()
	if err != nil {
		return feedback.Store{}, feedback.Reviewer{}, err
	}
	if cfg.Operator.ActorID == "" {
		return feedback.Store{}, feedback.Reviewer{}, errors.New("this action needs operator.actor_id in the config: there is no default reviewer")
	}
	if err := confirm(cmd, cfg.Workspace.ID, action, yes); err != nil {
		return feedback.Store{}, feedback.Reviewer{}, err
	}
	store, cfg, err := openFeedback(cmd, g)
	return store, feedback.Reviewer{WorkspaceID: cfg.Workspace.ID, ActorID: cfg.Operator.ActorID, Role: feedback.RoleOperator}, err
}

func newFeedbackList(g *globals) *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Example: `  kfactory feedback list --status new`,
		Short:   "List feedback with its classification and dispositions, 100 per page",
		RunE: func(cmd *cobra.Command, _ []string) error {
			after, err := experience.ParseCursor(f.cursor)
			if err != nil {
				return usagef("invalid --cursor")
			}
			store, cfg, err := openFeedback(cmd, g)
			if err != nil {
				return err
			}
			defer store.DB.Close()
			filter := feedback.Filter{Kind: feedback.Kind(f.kind), Scope: feedback.Scope(f.scope), Status: feedback.Status(f.status),
				Authority: feedback.Authority(f.authority), Channel: feedback.Channel(f.channel), Disposition: feedback.Disposition(f.disposition),
				URI: f.uri, RunID: f.run}
			records, err := store.List(cmd.Context(), cfg.Workspace.ID, filter, after, f.limit)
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
			return emit(cmd, f.format, body, nil)
		},
	}
	formatFlag(cmd, &f.format)
	enumFlag(cmd, &f.kind, "kind", "", "classification kind", feedbackKinds...)
	enumFlag(cmd, &f.scope, "scope", "", "scope", "task", "actor", "team", "workspace")
	enumFlag(cmd, &f.status, "status", "", "status", "new", "classified", "linked", "dismissed", "expired")
	enumFlag(cmd, &f.authority, "authority", "", "authority", "unverified", "reviewer-attested", "source-backed")
	enumFlag(cmd, &f.channel, "channel", "", "channel", "mcp", "http", "experience", "pr-diff", "reviewer")
	enumFlag(cmd, &f.disposition, "disposition", "", "disposition", "considered", "cited", "merged", "rejected", "superseded", "duplicate")
	cmd.Flags().StringVar(&f.uri, "knowledge-uri", "", "exact knowledge URI")
	cmd.Flags().StringVar(&f.run, "run", "", "run ID")
	cmd.Flags().StringVar(&f.cursor, "cursor", "", "next_cursor from a previous page")
	cmd.Flags().IntVar(&f.limit, "limit", 100, "page size, at most 100")
	return cmd
}

func newFeedbackShow(g *globals) *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "show <feedback-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory feedback show 2f4e8a6b-7a1d-4f0f-9d55-5f0c8f1f7e21`,
		Short:   "Show one feedback, its classification and its proposal links",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, cfg, err := openFeedback(cmd, g)
			if err != nil {
				return err
			}
			defer store.DB.Close()
			rec, err := store.Get(cmd.Context(), cfg.Workspace.ID, args[0])
			if err != nil {
				return err
			}
			return emit(cmd, f.format, rec, nil)
		},
	}
	formatFlag(cmd, &f.format)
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

func newFeedbackClassify(g *globals) *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "classify <feedback-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory feedback classify 2f4e8a6b-7a1d-4f0f-9d55-5f0c8f1f7e21 --kind domain-correction --scope workspace --reason workspace-shareable`,
		Short:   "Record a classification, optionally an attestation (operator)",
		RunE: func(cmd *cobra.Command, args []string) error {
			var until *time.Time
			if f.until != "" {
				t, err := time.Parse(time.RFC3339, f.until)
				if err != nil {
					return usagef("--valid-until must be RFC 3339")
				}
				t = t.UTC()
				until = &t
			}
			store, who, err := openReviewer(cmd, g, "classification of feedback "+args[0], f.yes)
			if err != nil {
				return err
			}
			defer store.DB.Close()
			d := feedback.Decision{Kind: feedback.Kind(f.kind), Scope: feedback.Scope(f.scope), ScopeID: f.scopeID, Attest: f.attest,
				ReasonCode: f.reason, Note: f.note, PolicyOwner: f.owner, ValidUntil: until}
			rec, err := store.Decide(cmd.Context(), who, args[0], d)
			if err != nil {
				return decisionError(err)
			}
			return emit(cmd, f.format, rec, nil)
		},
	}
	formatFlag(cmd, &f.format)
	enumFlag(cmd, &f.kind, "kind", "", "classification kind", feedbackKinds...)
	enumFlag(cmd, &f.scope, "scope", "", "scope", "task", "actor", "team", "workspace")
	cmd.Flags().StringVar(&f.scopeID, "scope-id", "", "team or task id when the scope needs one")
	cmd.Flags().StringVar(&f.until, "valid-until", "", "RFC 3339 expiry. A temporary exception needs one")
	cmd.Flags().StringVar(&f.owner, "policy-owner", "", "named owner of a temporary exception")
	cmd.Flags().BoolVar(&f.attest, "attest", false, "record reviewer-attested authority. A lead, not publication authority")
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code, for example workspace-shareable")
	cmd.Flags().StringVar(&f.note, "note", "", "optional note, at most 200 bytes, never a secret")
	yesFlag(cmd, &f.yes)
	required(cmd, "kind", "scope", "reason")
	return cmd
}

func newFeedbackDismiss(g *globals) *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "dismiss <feedback-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory feedback dismiss 2f4e8a6b-7a1d-4f0f-9d55-5f0c8f1f7e21 --reason not-applicable`,
		Short:   "Dismiss feedback so it is never offered again (operator)",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, who, err := openReviewer(cmd, g, "dismissal of feedback "+args[0], f.yes)
			if err != nil {
				return err
			}
			defer store.DB.Close()
			rec, err := store.Dismiss(cmd.Context(), who, args[0], f.reason, f.note)
			if err != nil {
				return decisionError(err)
			}
			return emit(cmd, f.format, rec, nil)
		},
	}
	formatFlag(cmd, &f.format)
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code")
	cmd.Flags().StringVar(&f.note, "note", "", "optional note, at most 200 bytes, never a secret")
	yesFlag(cmd, &f.yes)
	required(cmd, "reason")
	return cmd
}

func newFeedbackIngest(g *globals) *cobra.Command {
	var f feedbackFlags
	cmd := &cobra.Command{
		Use: "ingest", Args: cobra.NoArgs,
		Example: `  kfactory feedback ingest`,
		Short:   "Store correction text from experience events as feedback (idempotent)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, cfg, err := openFeedback(cmd, g)
			if err != nil {
				return err
			}
			defer store.DB.Close()
			res, err := store.Sync(cmd.Context(), experience.Store{DB: store.DB}, cfg.Workspace.ID, f.pages)
			if err != nil {
				return err
			}
			return emit(cmd, f.format, res, nil)
		},
	}
	formatFlag(cmd, &f.format)
	cmd.Flags().IntVar(&f.pages, "pages", 10, "pages of 100 events to read, at most 50")
	return cmd
}
