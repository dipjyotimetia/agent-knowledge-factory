package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/spf13/cobra"
)

func newValidate() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "validate <path>",
		Short: "Validate an OKF v0.3 bundle, any Agent Skills and any data-access contracts under it",
		Long: `Validate a knowledge tree. Besides OKF and Agent Skills it checks every
data-access page that carries a data_access block (data-access contracts): required fields,
enums, read-only mode, parameter schema, and the absence of credentials, URLs,
queries and customer data. Each finding prints a stable code and a field path,
never the offending value. The source registry is not consulted here, so
source_ref and sources are reported as unverified: the publication gate
checks them against the workspace's registered sources.`,
		Example: `  kfactory validate ./knowledge
  kfactory validate ./knowledge --format json`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFiles,
		RunE: func(cmd *cobra.Command, args []string) error {
			bundle, err := okf.Load(args[0], okf.Options{})
			if err != nil {
				return err
			}
			view := validateView{Diagnostics: []diagnostic{}}
			for _, d := range bundle.Diagnostics {
				view.add(d.Path, string(d.Severity), "", d.Message, d.String())
			}
			loaded, err := skills.LoadTree(args[0])
			if err != nil {
				return err
			}
			ok := bundle.Conformant()
			contracts := dataaccess.CheckBundle(bundle, nil, dataaccess.DefaultPolicy())
			for _, d := range contracts.Diagnostics {
				view.add(d.Path, string(d.Severity), "", d.Message, d.String())
			}
			if contracts.Failed() {
				ok = false
			}
			// knowledge lifecycle metadata. Completeness findings are warnings here:
			// whether an item is new is decided against a baseline release.
			var dirs []string
			for _, skill := range loaded {
				if rel, err := filepath.Rel(bundle.Root, skill.Dir); err == nil {
					dirs = append(dirs, filepath.ToSlash(rel))
				}
			}
			findings := lifecycle.Check(lifecycle.BundleItems(bundle, dirs, nil), lifecycle.CheckOptions{})
			for _, f := range findings {
				view.add(f.Path, string(f.Severity), f.Code, f.Message, f.Diagnostic().String())
			}
			if len(lifecycle.Errors(findings)) > 0 {
				ok = false
			}
			for _, skill := range loaded {
				for _, d := range skill.Diagnostics {
					view.add(d.Path, string(d.Severity), "", d.Message, fmt.Sprintf("%s: %s: %s", skill.Name, d.Severity, d.Message))
				}
				if !skill.Valid() {
					ok = false
				}
			}
			view.Valid, view.Concepts, view.Skills, view.Contracts = ok, len(bundle.Concepts), len(loaded), len(contracts.Contracts)
			if err := emit(cmd, format, view, view.print); err != nil {
				return err
			}
			if !ok {
				return errors.New("validation failed")
			}
			return nil
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

type validateView struct {
	Valid       bool         `json:"valid"`
	Concepts    int          `json:"concepts"`
	Skills      int          `json:"skills"`
	Contracts   int          `json:"data_access_contracts"`
	Diagnostics []diagnostic `json:"diagnostics"`
}

type diagnostic struct {
	Path     string `json:"path"`
	Severity string `json:"severity"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
	line     string
}

func (v *validateView) add(path, severity, code, message, line string) {
	v.Diagnostics = append(v.Diagnostics, diagnostic{path, severity, code, message, line})
}

func (v *validateView) print(w io.Writer) error {
	for _, d := range v.Diagnostics {
		fmt.Fprintln(w, printable(d.line))
	}
	if !v.Valid {
		return nil
	}
	_, err := fmt.Fprintf(w, "valid: %d concepts, %d skills, %d data-access contracts\n", v.Concepts, v.Skills, v.Contracts)
	return err
}
