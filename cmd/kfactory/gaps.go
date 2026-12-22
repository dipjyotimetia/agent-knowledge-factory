package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/spf13/cobra"
)

func newGaps(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "gaps", Short: "List and triage gap reports"}
	cmd.AddCommand(newGapsList(g), newGapsShow(g), newGapsTriage(g), newGapsReport(g))
	return cmd
}

func newGapsList(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:     "list",
		Example: `  kfactory gaps list --format json`,
		Short:   "List gap reports",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, svc, id, err := openGaps(cmd, g)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			list, err := svc.List(cmd.Context(), id)
			if err != nil {
				return err
			}
			if list == nil {
				list = []domain.Gap{}
			}
			return emit(cmd, format, map[string]any{"gaps": list}, func(w io.Writer) error {
				if len(list) == 0 {
					_, err := fmt.Fprintln(w, "no gaps")
					return err
				}
				rows := make([][]string, len(list))
				for i, gap := range list {
					rows[i] = []string{gap.ID, gap.State, gap.Report.Summary}
				}
				return printTable(w, []string{"ID", "STATE", "SUMMARY"}, rows)
			})
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

func newGapsShow(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:     "show <gap-id>",
		Example: `  kfactory gaps show 0b9d6c1e-6f0f-4b54-9d0a-3f1f6f0c2a11`,
		Short:   "Show one gap and the submissions linked to its investigation",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, svc, id, err := openGaps(cmd, g)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			canonical, related, err := svc.Linked(cmd.Context(), id, args[0])
			if err != nil {
				return err
			}
			return emit(cmd, format, map[string]any{"canonical": canonical, "linked": related}, nil)
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

func newGapsTriage(g *globals) *cobra.Command {
	var reason, format string
	cmd := &cobra.Command{
		Use:     "triage <gap-id>",
		Example: `  kfactory gaps triage 0b9d6c1e-6f0f-4b54-9d0a-3f1f6f0c2a11 --reason "owned by payments"`,
		Short:   "Move a new gap to triaged",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, svc, id, err := openGaps(cmd, g)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			gap, err := svc.Transition(cmd.Context(), id, args[0], domain.StateTriaged, "cli", reason)
			if err != nil {
				return err
			}
			return emitGap(cmd, format, gap)
		},
	}
	formatFlag(cmd, &format)
	cmd.Flags().StringVar(&reason, "reason", "triaged from the CLI", "why the gap is triaged")
	return cmd
}

func newGapsReport(g *globals) *cobra.Command {
	var file, agent, format string
	cmd := &cobra.Command{
		Use:     "report",
		Example: `  kfactory gaps report --file gap.json`,
		Short:   "Record a gap report and queue its investigation",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := readGapReport(cmd, file)
			if err != nil {
				return err
			}
			cfg, svc, id, err := openGaps(cmd, g)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			if report.WorkspaceID == "" {
				report.WorkspaceID = id
			}
			if report.WorkspaceID != id {
				return errors.New("gap report workspace mismatch")
			}
			principal := auth.Principal{WorkspaceID: id}
			if report.TraceRef != nil && cfg.Workspace.ID == id {
				principal.Role, principal.ActorID = auth.RoleCurator, cfg.Traces.OperatorActorID
			}
			gap, err := svc.ReportAs(cmd.Context(), report, agent, principal)
			if err != nil {
				return err
			}
			target := gap.ID
			if gap.CanonicalID != "" {
				target = gap.CanonicalID
			}
			if !cfg.Switches.PauseIntake {
				if cfg.Workspace.ID == id {
					store, err := runtime.InvestigationStore(cfg, svc.DB)
					if err != nil {
						return err
					}
					starter := workflows.AttemptStarter{Store: store}
					if err = starter.StartInvestigation(cmd.Context(), target); err != nil {
						return err
					}
				}
			}
			return emitGap(cmd, format, gap)
		},
	}
	formatFlag(cmd, &format)
	fileFlag(cmd, &file, "file", "gap report JSON file, or - for standard input", "json")
	required(cmd, "file")
	cmd.Flags().StringVar(&agent, "agent", "cli", "agent id stored with the report")
	return cmd
}

// maxGapReport bounds the report file. The service applies the field limits.
const maxGapReport = 1 << 20

// readGapReport reads one report. An unknown field is refused, so a misspelled
// one is not silently dropped from the record.
func readGapReport(cmd *cobra.Command, path string) (domain.GapReport, error) {
	var report domain.GapReport
	in := cmd.InOrStdin()
	if path != "-" {
		file, err := os.Open(path) // #nosec G304 -- path is the operator --file flag, not request input
		if err != nil {
			return report, err
		}
		defer file.Close()
		in = file
	}
	raw, err := io.ReadAll(io.LimitReader(in, maxGapReport+1))
	if err != nil {
		return report, fmt.Errorf("read gap report: %w", err)
	}
	if len(raw) > maxGapReport {
		return report, fmt.Errorf("the gap report is larger than %d bytes", maxGapReport)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		return report, fmt.Errorf("gap report: %w", err)
	}
	if dec.More() {
		return report, errors.New("gap report: the file holds more than one JSON value")
	}
	return report, nil
}

func emitGap(cmd *cobra.Command, format string, gap domain.Gap) error {
	return emit(cmd, format, gap, func(w io.Writer) error {
		_, err := fmt.Fprintln(w, gap.ID, gap.State)
		return err
	})
}

func openGaps(cmd *cobra.Command, g *globals) (config.Config, *gaps.Service, string, error) {
	cfg, id, err := g.open()
	if err != nil {
		return cfg, nil, "", err
	}
	svc, err := openIndex(cmd.Context(), cfg, id)
	if err != nil {
		return cfg, nil, "", err
	}
	return cfg, gaps.NewService(svc.DB), id, nil
}
