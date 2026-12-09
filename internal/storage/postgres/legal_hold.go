package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/jackc/pgx/v5"
)

// ErrOperatorRequired is returned when a connection lacks the akf_operator
// capability for an operator-only change.
var ErrOperatorRequired = errors.New("the operator database role is required")

var legalHoldReason = regexp.MustCompile(`^[a-z][a-z0-9-]{2,47}$`)

// LegalHold is the persisted legal hold of a workspace.
type LegalHold struct {
	Active bool
	Reason string
	Actor  string
	Since  *time.Time
}

// RequireOperatorTx fails unless the connection carries the operator
// capability (akf_is_operator).
func RequireOperatorTx(ctx context.Context, tx pgx.Tx) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT akf_is_operator()`).Scan(&ok); err != nil {
		return fmt.Errorf("check operator role: %w", err)
	}
	if !ok {
		return ErrOperatorRequired
	}
	return nil
}

// GetLegalHold reads the legal hold of a workspace. It returns ErrNotFound
// when the workspace does not exist.
func (db *DB) GetLegalHold(ctx context.Context, workspaceID string) (LegalHold, error) {
	var h LegalHold
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT legal_hold, legal_hold_reason, legal_hold_actor, legal_hold_at FROM workspaces WHERE id=$1`, workspaceID).
			Scan(&h.Active, &h.Reason, &h.Actor, &h.Since)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return LegalHold{}, ErrNotFound
	}
	if err != nil {
		return LegalHold{}, fmt.Errorf("get legal hold: %w", err)
	}
	return h, nil
}

// SetLegalHold places (on=true) or lifts a workspace legal hold. While a hold
// is set, EnforceRetention deletes nothing and erasure is refused. Only the
// operator role may change it: this checks the role first and the database
// legal hold trigger rejects any other writer. The change is written
// to the audit log with the reason code and actor, never a note. Setting a
// hold that is already set, or lifting one that is not, changes nothing and
// reports changed=false.
func (db *DB) SetLegalHold(ctx context.Context, workspaceID string, on bool, reason, actor string) (changed bool, err error) {
	if !legalHoldReason.MatchString(reason) {
		return false, fmt.Errorf("legal hold reason must match %s", legalHoldReason)
	}
	if actor == "" || len(actor) > 128 {
		return false, errors.New("legal hold needs the operator actor id")
	}
	err = db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		if err := RequireOperatorTx(ctx, tx); err != nil {
			return err
		}
		var current bool
		if err := tx.QueryRow(ctx, `SELECT legal_hold FROM workspaces WHERE id=$1 FOR UPDATE`, workspaceID).Scan(&current); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("read legal hold: %w", err)
		}
		if current == on {
			return nil
		}
		if on {
			_, err := tx.Exec(ctx, `UPDATE workspaces SET legal_hold=true, legal_hold_reason=$2, legal_hold_actor=$3, legal_hold_at=clock_timestamp() WHERE id=$1`,
				workspaceID, reason, actor)
			if err != nil {
				return fmt.Errorf("set legal hold: %w", err)
			}
		} else if _, err := tx.Exec(ctx, `UPDATE workspaces SET legal_hold=false, legal_hold_reason='', legal_hold_actor='', legal_hold_at=NULL WHERE id=$1`, workspaceID); err != nil {
			return fmt.Errorf("clear legal hold: %w", err)
		}
		action := "legal-hold-cleared"
		if on {
			action = "legal-hold-set"
		}
		changed = true
		_, err := audit.Append(ctx, tx, workspaceID, audit.Event{Actor: actor, Action: action, ObjectType: "workspace", ObjectID: workspaceID,
			Details: map[string]any{"reason": reason}})
		return err
	})
	if err != nil {
		// The transaction rolled back: nothing changed.
		return false, err
	}
	return changed, nil
}
