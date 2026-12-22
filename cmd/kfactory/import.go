package main

import (
	"fmt"
	"io"
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/importer"
	"github.com/spf13/cobra"
)

func newImport() *cobra.Command {
	var opt importer.Options
	var mappingPath, format string
	cmd := &cobra.Command{
		Use:   "import <dir-or-file>... --out <knowledge-checkout>",
		Short: "Convert local Markdown, HTML, text, docx and PDF files into draft OKF concepts",
		Long: `Bulk-import existing content into a local checkout of the knowledge
repository. Every generated concept is status draft, carries its source path
and SHA-256 digest under x-akf-import, and is not served by search until a
reviewer promotes it.

The command reads local files only. It never writes to Git, pushes, opens a
pull request, calls a model, fetches a URL or executes anything it reads.
Symlinks and hidden files are skipped. A file that matches a secret rule is
skipped, or with --redact-secrets has the matching lines replaced. Nothing is
written unless every generated concept validates; --dry-run writes nothing.
Review the result, commit it on a branch and open a pull request.
See docs/runbooks/bulk-import.md.`,
		Example: `  kfactory import ./wiki-export --out ./knowledge --owner docs-team --domain payments --dry-run
  kfactory import ./wiki-export --out ./knowledge --mapping import-map.yaml`,
		Args:              cobra.MinimumNArgs(1),
		ValidArgsFunction: completeFiles,
		RunE: func(cmd *cobra.Command, args []string) error {
			opt.Inputs = args
			if mappingPath != "" {
				m, err := importer.LoadMapping(mappingPath)
				if err != nil {
					return err
				}
				opt.Mapping = m
			}
			rep, err := importer.Run(opt)
			if err != nil {
				return err
			}
			if err := emit(cmd, format, rep, func(w io.Writer) error {
				printImport(w, rep)
				return nil
			}); err != nil {
				return err
			}
			if !rep.Valid {
				return importer.ErrInvalid
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opt.OutDir, "out", "", "local knowledge checkout to write into (required)")
	cmd.Flags().StringVar(&opt.Prefix, "prefix", importer.DefaultPrefix, "directory under --out that receives imported concepts")
	cmd.Flags().StringVar(&opt.Label, "label", "", "source label used in provenance and paths (default: input directory name)")
	cmd.Flags().StringVar(&opt.Flags.Owner, "owner", "", "x-akf-owner for every item without a mapping rule")
	cmd.Flags().StringVar(&opt.Flags.Domain, "domain", "", "x-akf-domain for every item without a mapping rule")
	cmd.Flags().StringVar(&opt.Flags.Type, "type", "", "OKF type (default "+importer.DefaultType+")")
	cmd.Flags().StringSliceVar(&opt.Flags.Tags, "tag", nil, "extra tag, repeatable")
	fileFlag(cmd, &mappingPath, "mapping", "YAML file mapping source path prefixes to owner, domain, type and tags", "yaml", "yml")
	cmd.Flags().BoolVar(&opt.RedactSecrets, "redact-secrets", false, "replace lines that match a secret rule instead of skipping the file")
	cmd.Flags().BoolVar(&opt.DryRun, "dry-run", false, "convert and validate, print the report, write nothing")
	formatFlag(cmd, &format)
	cmd.Flags().Int64Var(&opt.MaxFileBytes, "max-file-bytes", importer.DefaultMaxFileBytes, "skip input files larger than this")
	cmd.Flags().IntVar(&opt.MaxFiles, "max-files", importer.DefaultMaxFiles, "refuse to run when more candidate files are found")
	cmd.Flags().StringVar(&opt.BundleTitle, "bundle-title", "", "title of index.md when --out has none")
	required(cmd, "out")
	_ = cmd.MarkFlagDirname("out")
	return cmd
}

func printImport(w io.Writer, rep *importer.Report) {
	mode := "import"
	if rep.DryRun {
		mode = "dry run"
	}
	fmt.Fprintf(w, "%s: scanned %d, imported %d, unchanged %d, skipped %d\n", mode, rep.Scanned, rep.Imported, rep.Unchanged, rep.Skipped)
	formats := make([]string, 0, len(rep.ByFormat))
	for f := range rep.ByFormat {
		formats = append(formats, f)
	}
	slices.Sort(formats)
	for _, f := range formats {
		fmt.Fprintf(w, "  %s: %d\n", f, rep.ByFormat[f])
	}
	for _, it := range rep.Items {
		fmt.Fprintf(w, "%s %s <- %s (%s)", it.Action, printable(it.Path), printable(it.Source), it.Format)
		if len(it.Redacted) > 0 {
			fmt.Fprintf(w, " redacted:%v", it.Redacted)
		}
		if len(it.Warnings) > 0 {
			fmt.Fprintf(w, " warnings:%s", printable(fmt.Sprint(it.Warnings)))
		}
		fmt.Fprintln(w)
	}
	for _, s := range rep.Skips {
		if s.Detail != "" {
			fmt.Fprintf(w, "skip %s: %s (%s)\n", printable(s.Source), s.Reason, printable(s.Detail))
		} else {
			fmt.Fprintf(w, "skip %s: %s\n", printable(s.Source), s.Reason)
		}
	}
	for _, msg := range rep.Warnings {
		fmt.Fprintf(w, "warning: %s\n", printable(msg))
	}
	for _, d := range rep.Diagnostics {
		fmt.Fprintln(w, printable(d))
	}
	switch {
	case !rep.Valid && rep.Written:
		fmt.Fprintf(w, "written to %s, but the bundle has validation errors above\n", rep.OutDir)
	case !rep.Valid:
		fmt.Fprintln(w, "invalid: nothing was written; fix the errors above")
	case rep.Written:
		fmt.Fprintf(w, "written to %s; review, commit on a branch and open a pull request\n", rep.OutDir)
	default:
		fmt.Fprintln(w, "valid")
	}
}
