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

func newAudit() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Inspect the hash-chained audit log",
	}
	cmd.AddCommand(newAuditVerify(), newAuditCheckpoint())
	return cmd
}

func newAuditVerify() *cobra.Command {
	var configPath, workspace, checkpointPath string
	var allowUnsigned bool
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check every audit hash, and optionally that the chain still holds stored checkpoints",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var checkpoints []audit.Checkpoint
			if checkpointPath != "" {
				var err error
				if checkpoints, err = readCheckpoints(checkpointPath); err != nil {
					return err
				}
			}
			svc, id, err := openIndex(cmd.Context(), configPath, workspace)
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
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "audit chain ok: %d rows (%d keyed), head chain_seq %d\n", rep.Rows, rep.KeyedRows, rep.HeadSeq)
			if len(checkpoints) > 0 {
				fmt.Fprintf(out, "%d checkpoint(s) match, %d of them unsigned\n", len(checkpoints), unsigned)
			} else {
				fmt.Fprintln(out, "no checkpoint given: deletion of the newest rows is not detectable without one")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&checkpointPath, "checkpoint", "", "file of one or more JSON checkpoints from 'kfactory audit checkpoint'")
	cmd.Flags().BoolVar(&allowUnsigned, "allow-unsigned", false, "accept unsigned checkpoints while an audit key is configured (checkpoints taken before the key was set)")
	return cmd
}

func newAuditCheckpoint() *cobra.Command {
	var configPath, workspace string
	cmd := &cobra.Command{
		Use:   "checkpoint",
		Short: "Verify the chain and print its signed head as JSON, for write-once storage",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, id, err := openIndex(cmd.Context(), configPath, workspace)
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
			enc := json.NewEncoder(cmd.OutOrStdout())
			return enc.Encode(cp)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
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
