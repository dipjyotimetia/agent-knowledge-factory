package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
)

func newAudit(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Inspect the hash-chained audit log",
	}
	cmd.AddCommand(newAuditVerify(g), newAuditCheckpoint(g))
	return cmd
}

func newAuditVerify(g *globals) *cobra.Command {
	var checkpointPath, format string
	var allowUnsigned bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check every audit hash, and optionally that the chain still holds stored checkpoints",
		Example: `  kfactory audit verify
  kfactory audit verify --checkpoint checkpoints.jsonl`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var checkpoints []audit.Checkpoint
			if checkpointPath != "" {
				var err error
				if checkpoints, err = readCheckpoints(checkpointPath); err != nil {
					return err
				}
			}
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			svc, err := openIndex(cmd.Context(), cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			var rep audit.Report
			unsigned := 0
			err = svc.DB.WithWorkspace(cmd.Context(), id, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				if rep, err = audit.VerifyReport(ctx, tx, id); err != nil {
					return err
				}
				for _, cp := range checkpoints {
					if cp.WorkspaceID != id {
						return fmt.Errorf("checkpoint is for workspace %q, not %q", cp.WorkspaceID, id)
					}
					if _, err := audit.VerifyCheckpoint(ctx, tx, cp, audit.CheckpointOptions{AllowUnsigned: allowUnsigned}); err != nil {
						if errors.Is(err, audit.ErrUnsignedCheckpoint) {
							return fmt.Errorf("checkpoint chain_seq %d: %w (pass --allow-unsigned for checkpoints taken before the key was set)", cp.ChainSeq, err)
						}
						return fmt.Errorf("checkpoint chain_seq %d: %w", cp.ChainSeq, err)
					}
					if cp.MACAlg == audit.MACNone {
						unsigned++
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			view := map[string]any{"workspace": id, "rows": rep.Rows, "keyed_rows": rep.KeyedRows, "head_seq": rep.HeadSeq,
				"checkpoints": len(checkpoints), "unsigned_checkpoints": unsigned}
			return emit(cmd, format, view, func(w io.Writer) error {
				fmt.Fprintf(w, "audit chain ok: %d rows (%d keyed), head chain_seq %d\n", rep.Rows, rep.KeyedRows, rep.HeadSeq)
				if len(checkpoints) > 0 {
					fmt.Fprintf(w, "%d checkpoint(s) match, %d of them unsigned\n", len(checkpoints), unsigned)
				} else {
					fmt.Fprintln(w, "no checkpoint given: deletion of the newest rows is not detectable without one")
				}
				return nil
			})
		},
	}
	formatFlag(cmd, &format)
	fileFlag(cmd, &checkpointPath, "checkpoint", "file of one or more JSON checkpoints from \"kfactory audit checkpoint\"", "json", "jsonl")
	cmd.Flags().BoolVar(&allowUnsigned, "allow-unsigned", false, "accept unsigned checkpoints while an audit key is configured (checkpoints taken before the key was set)")
	return cmd
}

func newAuditCheckpoint(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "checkpoint",
		Short:   "Verify the chain and print its signed head as JSON, for write-once storage",
		Example: "  kfactory audit checkpoint >> checkpoints.jsonl",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			svc, err := openIndex(cmd.Context(), cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			var cp audit.Checkpoint
			err = svc.DB.WithWorkspace(cmd.Context(), id, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				cp, err = audit.NewCheckpoint(ctx, tx, id, time.Now())
				return err
			})
			if err != nil {
				return err
			}
			if cp.MACAlg == audit.MACNone {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning: audit.hmac_key_ref is not set; the checkpoint is unsigned")
			}
			return printJSON(cmd.OutOrStdout(), cp)
		},
	}
	return cmd
}

// readCheckpoints reads a stream of JSON checkpoint objects (one file, or
// several concatenated). Unknown fields are refused.
func readCheckpoints(path string) ([]audit.Checkpoint, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-supplied local file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(io.LimitReader(f, 16<<20))
	dec.DisallowUnknownFields()
	var out []audit.Checkpoint
	for {
		var cp audit.Checkpoint
		if err := dec.Decode(&cp); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("read checkpoint: %w", err)
		}
		out = append(out, cp)
	}
	if len(out) == 0 {
		return nil, errors.New("checkpoint file holds no checkpoint")
	}
	return out, nil
}
