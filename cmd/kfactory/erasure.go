package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/erasure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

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

func newErasure(g *globals) *cobra.Command {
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
	cmd.AddCommand(newErasureErase(g), newErasureExport(g), newErasureApply(g))
	return cmd
}

func newErasureErase(g *globals) *cobra.Command {
	var sourceID, location, term, reason, format string
	var termStdin, dryRun, yes bool
	cmd := &cobra.Command{
		Use:  "erase",
		Args: cobra.NoArgs,
		Example: `  printf '%s\n' 'Jane Q. Example' | kfactory erasure erase --term-stdin --reason data-subject-request --dry-run
  kfactory erasure erase --source-id wiki --location pages/42 --reason takedown`,
		Short: "Erase one target: --source-id with --location, or a term (prefer --term-stdin)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if termStdin {
				if !yes && !dryRun {
					return usagef("--term-stdin reads the term from stdin, so it needs --yes")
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
			cfg, db, err := g.operatorDB(cmd, action, yes)
			if err != nil {
				return err
			}
			defer db.Close()
			rep, err := erasure.Apply(cmd.Context(), db, cfg.Workspace.ID, erasure.Request{SourceID: sourceID, Location: location, Term: term,
				Reason: reason, Actor: cfg.Operator.ActorID, DryRun: dryRun})
			if err != nil {
				return operatorError(err)
			}
			return emit(cmd, format, rep, func(w io.Writer) error {
				printErasure(w, rep)
				return nil
			})
		},
	}
	formatFlag(cmd, &format)
	yesFlag(cmd, &yes)
	cmd.Flags().StringVar(&sourceID, "source-id", "", "registered source id of the object")
	cmd.Flags().StringVar(&location, "location", "", "object location within the source")
	cmd.Flags().StringVar(&term, "term", "", "free-text term (lands in shell history; prefer --term-stdin)")
	cmd.Flags().BoolVar(&termStdin, "term-stdin", false, "read the term from the first line of stdin")
	cmd.Flags().StringVar(&reason, "reason", "", "stable reason code, for example data-subject-request or takedown")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report what would be erased and change nothing")
	required(cmd, "reason")
	cmd.MarkFlagsRequiredTogether("source-id", "location")
	cmd.MarkFlagsOneRequired("source-id", "term", "term-stdin")
	cmd.MarkFlagsMutuallyExclusive("source-id", "term", "term-stdin")
	return cmd
}

func printErasure(out io.Writer, rep erasure.Report) {
	if rep.DryRun {
		fmt.Fprintln(out, "dry run: nothing was changed")
	} else {
		fmt.Fprintf(out, "erasure %s\n", rep.ID)
	}
	fmt.Fprintf(out, "kind %s\ntarget-digest %s\n", rep.Kind, rep.TargetDigest)
	for _, k := range slices.Sorted(maps.Keys(rep.Counts)) {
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
		fmt.Fprintf(out, "  %s %s %s (%s)\n", q.GitSHA, printable(q.Path), printable(q.URI), state)
	}
	if rep.Notice != "" {
		fmt.Fprintf(out, "notice: %s\n", rep.Notice)
	}
	fmt.Fprintln(out, "Open a pull request that removes the content; if it must leave Git history, follow docs/runbooks/erasure.md.")
}

func newErasureExport(g *globals) *cobra.Command {
	var outPath string
	cmd := &cobra.Command{
		Use:     "export",
		Args:    cobra.NoArgs,
		Example: `  kfactory erasure export --out erasure-ledger.jsonl`,
		Short:   "Write the erasure ledger as JSON lines (digests and row keys, never values)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := g.operatorDB(cmd, "", false)
			if err != nil {
				return err
			}
			defer db.Close()
			entries, err := erasure.Export(cmd.Context(), db, cfg.Workspace.ID)
			if err != nil {
				return operatorError(err)
			}
			write := func(w io.Writer) error {
				enc := json.NewEncoder(w)
				for _, e := range entries {
					if err := enc.Encode(e); err != nil {
						return err
					}
				}
				return nil
			}
			if outPath == "" || outPath == "-" {
				return write(cmd.OutOrStdout())
			}
			if err := writeFile(outPath, write); err != nil {
				return fmt.Errorf("write ledger: %w", err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "exported %d erasure entries\n", len(entries))
			return err
		},
	}
	fileFlag(cmd, &outPath, "out", "write to this file instead of standard output")
	return cmd
}

func newErasureApply(g *globals) *cobra.Command {
	var inPath, format string
	var yes bool
	cmd := &cobra.Command{
		Use:     "apply",
		Args:    cobra.NoArgs,
		Example: `  kfactory erasure apply --file erasure-ledger.jsonl`,
		Short:   "Re-apply an exported erasure ledger, for example after a backup restore",
		RunE: func(cmd *cobra.Command, _ []string) error {
			entries, err := readLedger(inPath)
			if err != nil {
				return err
			}
			cfg, db, err := g.operatorDB(cmd, "erasure re-apply", yes)
			if err != nil {
				return err
			}
			defer db.Close()
			res, err := erasure.Reapply(cmd.Context(), db, cfg.Workspace.ID, cfg.Operator.ActorID, entries)
			if err != nil {
				return operatorError(err)
			}
			return emit(cmd, format, res, func(w io.Writer) error {
				fmt.Fprintf(w, "entries %d\ninserted %d\nre-revoked %d\n", res.Entries, res.Inserted, res.Revoked)
				for _, k := range slices.Sorted(maps.Keys(res.Counts)) {
					fmt.Fprintf(w, "removed %s %d\n", k, res.Counts[k])
				}
				return nil
			})
		},
	}
	formatFlag(cmd, &format)
	yesFlag(cmd, &yes)
	fileFlag(cmd, &inPath, "file", "ledger file written by \"kfactory erasure export\"", "json", "jsonl")
	required(cmd, "file")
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

func newLegalHold(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "legal-hold",
		Short: "Set, clear or show the workspace legal hold (operator only)",
		Long: `A legal hold suspends every retention delete (including release pruning and
the embedding purge) and refuses erasure until it is cleared. Setting and clearing
need the akf_operator role and are written to the audit log.`,
	}
	var format string
	status := &cobra.Command{
		Use:     "status",
		Short:   "Show the legal hold",
		Example: "  kfactory legal-hold status",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := g.operatorDB(cmd, "", false)
			if err != nil {
				return err
			}
			defer db.Close()
			h, err := db.GetLegalHold(cmd.Context(), cfg.Workspace.ID)
			if err != nil {
				return err
			}
			return emitLegalHold(cmd, format, h, false)
		},
	}
	formatFlag(status, &format)
	cmd.AddCommand(status, newLegalHoldChange(g, true), newLegalHoldChange(g, false))
	return cmd
}

func emitLegalHold(cmd *cobra.Command, format string, h postgres.LegalHold, noChange bool) error {
	view := struct {
		Active   bool       `json:"active"`
		Reason   string     `json:"reason,omitempty"`
		Actor    string     `json:"actor,omitempty"`
		Since    *time.Time `json:"since,omitempty"`
		NoChange bool       `json:"no_change,omitempty"`
	}{h.Active, h.Reason, h.Actor, h.Since, noChange}
	return emit(cmd, format, view, func(w io.Writer) error {
		if noChange {
			fmt.Fprintln(w, "no-change")
		}
		printLegalHold(w, h)
		return nil
	})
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

func newLegalHoldChange(g *globals, on bool) *cobra.Command {
	var reason, format string
	var yes bool
	use, short, action := "clear", "Clear the legal hold; retention resumes on its next pass", "clearing the legal hold"
	if on {
		use, short, action = "set", "Set the legal hold; retention deletes and erasure stop", "setting a legal hold"
	}
	cmd := &cobra.Command{
		Use:     use,
		Short:   short,
		Example: "  kfactory legal-hold " + use + " --reason litigation",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := g.operatorDB(cmd, action, yes)
			if err != nil {
				return err
			}
			defer db.Close()
			changed, err := db.SetLegalHold(context.WithoutCancel(cmd.Context()), cfg.Workspace.ID, on, reason, cfg.Operator.ActorID)
			if err != nil {
				return operatorError(err)
			}
			h, err := db.GetLegalHold(cmd.Context(), cfg.Workspace.ID)
			if err != nil {
				return err
			}
			return emitLegalHold(cmd, format, h, !changed)
		},
	}
	formatFlag(cmd, &format)
	yesFlag(cmd, &yes)
	cmd.Flags().StringVar(&reason, "reason", "", "stable reason code, for example litigation or regulator-request")
	required(cmd, "reason")
	return cmd
}
