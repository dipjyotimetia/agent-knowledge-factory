package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/erasure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

// operatorFlags are the shared flags of the operator-only data commands
// (erasure, legal hold). They use the operator identity in configuration
// (operator.actor_id) and the akf_operator connection
// (AKF_OPERATOR_DATABASE_URL), as publication control does.
type operatorFlags struct {
	configPath, workspace string
	yes                   bool
}

func (o *operatorFlags) bind(cmd *cobra.Command, mutating bool) {
	cmd.Flags().StringVar(&o.configPath, "config", "", "config file")
	cmd.Flags().StringVar(&o.workspace, "workspace", "", "must match workspace.workspace_id in the config")
	if mutating {
		cmd.Flags().BoolVar(&o.yes, "yes", false, "confirm without a prompt")
	}
}

// open authenticates the local operator, optionally confirms, and opens the
// operator database connection.
func (o *operatorFlags) open(cmd *cobra.Command, action string) (config.Config, string, *postgres.DB, error) {
	cfg, id, err := loadOps(o.configPath, o.workspace)
	if err != nil {
		return cfg, "", nil, err
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return cfg, "", nil, errors.New("the workspace must be named in the config and match --workspace")
	}
	if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
		return cfg, "", nil, errors.New("this command needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
	}
	if action != "" {
		if err := confirm(cmd, id, action, o.yes); err != nil {
			return cfg, "", nil, err
		}
	}
	db, err := postgres.Open(cmd.Context(), cfg.Operator.DatabaseURL)
	if err != nil {
		return cfg, "", nil, err
	}
	return cfg, id, db, nil
}

func operatorError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, postgres.ErrOperatorRequired):
		return errors.New("the database connection lacks the akf_operator role")
	case errors.Is(err, postgres.ErrLegalHold):
		return errors.New("the workspace is under a legal hold: clear it with `kfactory legal-hold clear` first (audited)")
	default:
		return err
	}
}

func newErasure() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "erasure",
		Short: "Erase a source object or a term from operational state (operator only)",
		Long: `Erasure is an operator capability for data-subject and takedown requests. It
purges retained snapshot bodies, embeddings, query logs, traces, feedback text and
curator payloads that contain the target, revokes a source object, and records a
ledger row that holds a salted digest of the target, never the value. It never
writes to Git: the report lists the knowledge items and paths that still quote
the target so a human can open a pull request or rewrite history
(docs/runbooks/erasure.md). Export the ledger after each erasure and keep it with
the backups; after a restore run "kfactory erasure apply".`,
	}
	cmd.AddCommand(newErasureErase(), newErasureExport(), newErasureApply())
	return cmd
}

func newErasureErase() *cobra.Command {
	var o operatorFlags
	var sourceID, location, term, reason string
	var termStdin, dryRun bool
	cmd := &cobra.Command{
		Use:   "erase",
		Short: "Erase one target: --source-id with --location, or a term (prefer --term-stdin)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if termStdin {
				if !o.yes && !dryRun {
					return errors.New("--term-stdin reads the term from stdin, so it needs --yes")
				}
				line, err := bufio.NewReader(io.LimitReader(cmd.InOrStdin(), erasure.MaxTermBytes+2)).ReadString('\n')
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				term = strings.TrimRight(line, "\r\n")
			}
			action := "erasure"
			if dryRun {
				action = ""
			}
			cfg, id, db, err := o.open(cmd, action)
			if err != nil {
				return err
			}
			defer db.Close()
			rep, err := erasure.Apply(cmd.Context(), db, id, erasure.Request{SourceID: sourceID, Location: location, Term: term,
				Reason: reason, Actor: cfg.Operator.ActorID, DryRun: dryRun})
			if err != nil {
				return operatorError(err)
			}
			printErasure(cmd.OutOrStdout(), rep)
			return nil
		},
	}
	o.bind(cmd, true)
	cmd.Flags().StringVar(&sourceID, "source-id", "", "registered source id of the object")
	cmd.Flags().StringVar(&location, "location", "", "object location within the source")
	cmd.Flags().StringVar(&term, "term", "", "free-text term (lands in shell history; prefer --term-stdin)")
	cmd.Flags().BoolVar(&termStdin, "term-stdin", false, "read the term from the first line of stdin")
	cmd.Flags().StringVar(&reason, "reason", "", "stable reason code, for example data-subject-request or takedown")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report what would be erased and change nothing")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func printErasure(out io.Writer, rep erasure.Report) {
	if rep.DryRun {
		fmt.Fprintln(out, "dry run: nothing was changed")
	} else {
		fmt.Fprintf(out, "erasure %s\n", rep.ID)
	}
	fmt.Fprintf(out, "kind %s\ntarget-digest %s\n", rep.Kind, rep.TargetDigest)
	keys := make([]string, 0, len(rep.Counts))
	for k := range rep.Counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(out, "removed %s %d\n", k, rep.Counts[k])
	}
	for _, k := range []string{"proposals", "gap_reports", "curator_decisions", "claim_conflicts", "learning_candidates",
		"procedure_candidates", "feedback_classifications"} {
		if n := rep.ReviewRecords[k]; n > 0 {
			fmt.Fprintf(out, "review-record %s %d (kept; decide manually)\n", k, n)
		}
	}
	if len(rep.Quoting) == 0 {
		fmt.Fprintln(out, "no indexed knowledge item quotes the target")
		return
	}
	fmt.Fprintf(out, "%d knowledge items still quote the target. Git is not changed by erasure:\n", len(rep.Quoting))
	for _, q := range rep.Quoting {
		state := "retained"
		if q.Active {
			state = "active"
		}
		fmt.Fprintf(out, "  %s %s %s (%s)\n", q.GitSHA, q.Path, q.URI, state)
	}
	if rep.Notice != "" {
		fmt.Fprintf(out, "notice: %s\n", rep.Notice)
	}
	fmt.Fprintln(out, "Open a pull request that removes the content; if it must leave Git history, follow docs/runbooks/erasure.md.")
}

func newErasureExport() *cobra.Command {
	var o operatorFlags
	var outPath string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Write the erasure ledger as JSON lines (digests and row keys, never values)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, id, db, err := o.open(cmd, "")
			if err != nil {
				return err
			}
			defer db.Close()
			entries, err := erasure.Export(cmd.Context(), db, id)
			if err != nil {
				return operatorError(err)
			}
			out := cmd.OutOrStdout()
			if outPath != "" && outPath != "-" {
				file, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- operator-chosen output path
				if err != nil {
					return err
				}
				defer file.Close()
				out = file
			}
			enc := json.NewEncoder(out)
			for _, e := range entries {
				if err := enc.Encode(e); err != nil {
					return err
				}
			}
			if outPath != "" && outPath != "-" {
				fmt.Fprintf(cmd.OutOrStdout(), "exported %d erasure entries\n", len(entries))
			}
			return nil
		},
	}
	o.bind(cmd, false)
	cmd.Flags().StringVar(&outPath, "out", "", "output file (default stdout)")
	return cmd
}

func newErasureApply() *cobra.Command {
	var o operatorFlags
	var inPath string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Re-apply an exported erasure ledger, for example after a backup restore",
		RunE: func(cmd *cobra.Command, _ []string) error {
			entries, err := readLedger(inPath)
			if err != nil {
				return err
			}
			cfg, id, db, err := o.open(cmd, "erasure re-apply")
			if err != nil {
				return err
			}
			defer db.Close()
			res, err := erasure.Reapply(cmd.Context(), db, id, cfg.Operator.ActorID, entries)
			if err != nil {
				return operatorError(err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "entries %d\ninserted %d\nre-revoked %d\n", res.Entries, res.Inserted, res.Revoked)
			keys := make([]string, 0, len(res.Counts))
			for k := range res.Counts {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				fmt.Fprintf(cmd.OutOrStdout(), "removed %s %d\n", k, res.Counts[k])
			}
			return nil
		},
	}
	o.bind(cmd, true)
	cmd.Flags().StringVar(&inPath, "file", "", "ledger file written by `kfactory erasure export`")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

func readLedger(path string) ([]erasure.Entry, error) {
	file, err := os.Open(path) // #nosec G304 -- operator-chosen ledger file
	if err != nil {
		return nil, err
	}
	defer file.Close()
	dec := json.NewDecoder(io.LimitReader(file, 256<<20))
	dec.DisallowUnknownFields()
	var out []erasure.Entry
	for {
		var e erasure.Entry
		if err := dec.Decode(&e); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("read ledger: %w", err)
		}
		out = append(out, e)
	}
}

func newLegalHold() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "legal-hold",
		Short: "Set, clear or show the workspace legal hold (operator only)",
		Long: `A legal hold suspends every retention delete (including release pruning and
the embedding purge) and refuses erasure until it is cleared. Setting and clearing
need the akf_operator role and are written to the audit log.`,
	}
	var statusFlags operatorFlags
	status := &cobra.Command{
		Use:   "status",
		Short: "Show the legal hold",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, id, db, err := statusFlags.open(cmd, "")
			if err != nil {
				return err
			}
			defer db.Close()
			h, err := db.GetLegalHold(cmd.Context(), id)
			if err != nil {
				return err
			}
			printLegalHold(cmd.OutOrStdout(), h)
			return nil
		},
	}
	statusFlags.bind(status, false)
	cmd.AddCommand(status, newLegalHoldChange(true), newLegalHoldChange(false))
	return cmd
}

func printLegalHold(out io.Writer, h postgres.LegalHold) {
	if !h.Active {
		fmt.Fprintln(out, "legal-hold off")
		return
	}
	fmt.Fprintf(out, "legal-hold on\nreason %s\nactor %s\n", h.Reason, h.Actor)
	if h.Since != nil {
		fmt.Fprintf(out, "since %s\n", h.Since.UTC().Format("2006-01-02T15:04:05Z"))
	}
}

func newLegalHoldChange(on bool) *cobra.Command {
	var o operatorFlags
	var reason string
	use, short, action := "clear", "Clear the legal hold; retention resumes on its next pass", "clearing the legal hold"
	if on {
		use, short, action = "set", "Set the legal hold; retention deletes and erasure stop", "setting a legal hold"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, db, err := o.open(cmd, action)
			if err != nil {
				return err
			}
			defer db.Close()
			changed, err := db.SetLegalHold(context.WithoutCancel(cmd.Context()), id, on, reason, cfg.Operator.ActorID)
			if err != nil {
				return operatorError(err)
			}
			if !changed {
				fmt.Fprintln(cmd.OutOrStdout(), "no-change")
			}
			h, err := db.GetLegalHold(cmd.Context(), id)
			if err != nil {
				return err
			}
			printLegalHold(cmd.OutOrStdout(), h)
			return nil
		},
	}
	o.bind(cmd, true)
	cmd.Flags().StringVar(&reason, "reason", "", "stable reason code, for example litigation or regulator-request")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}
