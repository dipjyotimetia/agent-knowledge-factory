package main

import (
	"fmt"
	"path/filepath"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/spf13/cobra"
)

func newValidate() *cobra.Command {
	return &cobra.Command{
		Use:   "validate [path]",
		Short: "Validate an OKF v0.3 bundle, any Agent Skills and any data-access contracts under it",
		Long: `Validate a knowledge tree. Besides OKF and Agent Skills it checks every
data-access page that carries a data_access block (KF-32): required fields,
enums, read-only mode, parameter schema, and the absence of credentials, URLs,
queries and customer data. Each finding prints a stable code and a field path,
never the offending value. The source registry is not consulted here, so
source_ref and sources are reported as unverified: the publication gate
checks them against the workspace's registered sources.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bundle, err := okf.Load(args[0], okf.Options{})
			if err != nil {
				return err
			}
			for _, d := range bundle.Diagnostics {
				fmt.Fprintln(cmd.OutOrStdout(), d.String())
			}
			loaded, err := skills.LoadTree(args[0])
			if err != nil {
				return err
			}
			ok := bundle.Conformant()
			contracts := dataaccess.CheckBundle(bundle, nil, dataaccess.DefaultPolicy())
			for _, d := range contracts.Diagnostics {
				fmt.Fprintln(cmd.OutOrStdout(), d.String())
			}
			if contracts.Failed() {
				ok = false
			}
			// KF-33 lifecycle metadata. Completeness findings are warnings here:
			// whether an item is new is decided against a baseline release.
			var dirs []string
			for _, skill := range loaded {
				if rel, err := filepath.Rel(bundle.Root, skill.Dir); err == nil {
					dirs = append(dirs, filepath.ToSlash(rel))
				}
			}
			findings := lifecycle.Check(lifecycle.BundleItems(bundle, dirs, nil), lifecycle.CheckOptions{})
			for _, f := range findings {
				fmt.Fprintln(cmd.OutOrStdout(), f.Diagnostic().String())
			}
			if len(lifecycle.Errors(findings)) > 0 {
				ok = false
			}
			for _, skill := range loaded {
				for _, d := range skill.Diagnostics {
					fmt.Fprintf(cmd.OutOrStdout(), "%s: %s: %s\n", skill.Name, d.Severity, d.Message)
				}
				if !skill.Valid() {
					ok = false
				}
			}
			if !ok {
				return fmt.Errorf("validation failed")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "valid: %d concepts, %d skills, %d data-access contracts (%d legacy advisory)\n",
				len(bundle.Concepts), len(loaded), len(contracts.Contracts), len(contracts.Legacy))
			return nil
		},
	}
}
