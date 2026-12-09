package audit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// CheckpointVersion is the format of a checkpoint document.
const CheckpointVersion = 1

// MAC algorithms of a checkpoint.
const (
	MACHMACSHA256 = "hmac-sha256"
	MACNone       = "none"
)

// Checkpoint is the signed head of one workspace chain. Operators store it
// outside the database, in write-once (object-lock) storage, so a later
// truncation or rewrite of the chain is detectable even by someone who can
// write to the database and recompute unkeyed hashes.
type Checkpoint struct {
	Version     int    `json:"version"`
	WorkspaceID string `json:"workspace_id"`
	ChainSeq    int64  `json:"chain_seq"`
	EventHash   string `json:"event_hash"`
	Time        string `json:"time"`
	MACAlg      string `json:"mac_alg"`
	KeyID       string `json:"key_id,omitempty"`
	MAC         string `json:"mac,omitempty"`
}

// Checkpoint errors.
var (
	// ErrCheckpointMismatch means the chain no longer holds the checkpointed
	// head: rows were deleted from the tail or rewritten.
	ErrCheckpointMismatch = errors.New("audit chain does not match the checkpoint")
	// ErrCheckpointSignature means the checkpoint document was altered or was
	// signed with another key.
	ErrCheckpointSignature = errors.New("audit checkpoint signature is invalid")
	// ErrUnsignedCheckpoint means the checkpoint is unsigned (mac_alg none)
	// while this process holds an audit key. Someone who can replace the
	// checkpoint file but lacks the key could otherwise swap a signed
	// checkpoint for an unsigned one naming a truncated head.
	ErrUnsignedCheckpoint = errors.New("audit checkpoint is unsigned while an audit key is configured")
)

// CheckpointOptions adjusts VerifyCheckpoint.
type CheckpointOptions struct {
	// AllowUnsigned accepts an unsigned checkpoint while a keyring is
	// configured, for checkpoints taken before the key was set. Without a
	// keyring an unsigned checkpoint is always accepted.
	AllowUnsigned bool
}

// NewCheckpoint verifies the chain and returns its signed head. It refuses to
// anchor a broken chain. With no keyring the checkpoint is unsigned (mac_alg
// none) and relies on the integrity of the storage that holds it.
func NewCheckpoint(ctx context.Context, tx pgx.Tx, workspaceID string, now time.Time) (Checkpoint, error) {
	rep, err := VerifyReport(ctx, tx, workspaceID)
	if err != nil {
		return Checkpoint{}, err
	}
	cp := Checkpoint{
		Version: CheckpointVersion, WorkspaceID: workspaceID, ChainSeq: rep.HeadSeq, EventHash: rep.HeadHash,
		Time: now.UTC().Format(time.RFC3339Nano), MACAlg: MACNone,
	}
	if id, key := keyring().signing(); key != nil {
		cp.MACAlg, cp.KeyID = MACHMACSHA256, id
		cp.MAC = cp.mac(key)
	}
	return cp, nil
}

// VerifyCheckpoint checks the signature of cp, verifies the chain, and checks
// that the chain still holds the checkpointed row with the same hash. Rows
// added after the checkpoint are allowed. While a keyring is configured an
// unsigned checkpoint is refused with ErrUnsignedCheckpoint unless
// opts.AllowUnsigned is set.
func VerifyCheckpoint(ctx context.Context, tx pgx.Tx, cp Checkpoint, opts CheckpointOptions) (Report, error) {
	if cp.Version != CheckpointVersion {
		return Report{}, fmt.Errorf("unsupported audit checkpoint version %d", cp.Version)
	}
	switch cp.MACAlg {
	case MACHMACSHA256:
		key, ok := keyring().lookup(cp.KeyID)
		if !ok {
			return Report{}, fmt.Errorf("%w %q for the checkpoint", ErrUnknownKey, cp.KeyID)
		}
		if !hmac.Equal([]byte(cp.mac(key)), []byte(cp.MAC)) {
			return Report{}, ErrCheckpointSignature
		}
	case MACNone:
		if cp.MAC != "" || cp.KeyID != "" {
			return Report{}, ErrCheckpointSignature
		}
		if _, key := keyring().signing(); key != nil && !opts.AllowUnsigned {
			return Report{}, ErrUnsignedCheckpoint
		}
	default:
		return Report{}, fmt.Errorf("unsupported audit checkpoint mac_alg %q", cp.MACAlg)
	}
	rep, err := VerifyReport(ctx, tx, cp.WorkspaceID)
	if err != nil {
		return Report{}, err
	}
	if cp.ChainSeq == 0 {
		return rep, nil
	}
	if rep.HeadSeq < cp.ChainSeq {
		return Report{}, fmt.Errorf("%w: head is chain_seq %d, checkpoint is %d", ErrCheckpointMismatch, rep.HeadSeq, cp.ChainSeq)
	}
	var stored string
	err = tx.QueryRow(ctx, `SELECT event_hash FROM audit_events WHERE workspace_id=$1 AND chain_seq=$2`, cp.WorkspaceID, cp.ChainSeq).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return Report{}, fmt.Errorf("%w: chain_seq %d is missing", ErrCheckpointMismatch, cp.ChainSeq)
	}
	if err != nil {
		return Report{}, fmt.Errorf("read checkpointed audit row: %w", err)
	}
	if !hmac.Equal([]byte(stored), []byte(cp.EventHash)) {
		return Report{}, fmt.Errorf("%w: chain_seq %d was rewritten", ErrCheckpointMismatch, cp.ChainSeq)
	}
	return rep, nil
}

func (cp Checkpoint) mac(key []byte) string {
	h := hmac.New(sha256.New, key)
	writeFields(h, "akf-audit-checkpoint/v1", cp.WorkspaceID, strconv.FormatInt(cp.ChainSeq, 10), cp.EventHash, cp.Time, cp.KeyID)
	return hex.EncodeToString(h.Sum(nil))
}
