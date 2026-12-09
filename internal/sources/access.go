package sources

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// Access is the one permission decision for source-derived knowledge.
// Serving, publication, evaluation and rollback all ask it, and every
// answer comes from the database function source_access_allowed, so a
// decision made in one place cannot differ from another. Unknown, expired and
// absent state all deny.
type Access struct {
	DB        *postgres.DB
	Workspace string
}

// AllowedSQL is the predicate that serving applies to a link row l. It is the
// same function the Go API calls, plus the link's own permanent revocation.
const AllowedSQL = `(l.link_state = 'active' AND source_access_allowed(l.workspace_id, l.source_id, l.location))`

// Decide answers whether the workspace may share one source object now.
func (a Access) Decide(ctx context.Context, ref Ref) (Decision, error) {
	var d Decision
	err := a.DB.WithWorkspace(ctx, a.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		d, err = DecideTx(ctx, tx, a.Workspace, ref)
		return err
	})
	return d, err
}

// DecideTx is Decide inside a caller's transaction, so a read and its
// permission check see the same committed state.
func DecideTx(ctx context.Context, tx pgx.Tx, workspace string, ref Ref) (Decision, error) {
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT source_access_allowed($1,$2,$3)`, workspace, ref.SourceID, ref.Location).Scan(&allowed); err != nil {
		return Decision{}, fmt.Errorf("decide source access: %w", err)
	}
	if allowed {
		return Decision{Allowed: true, Reason: "ok"}, nil
	}
	return Decision{Reason: denyReason(ctx, tx, workspace, ref)}, nil
}

// denyReason explains a denial. It is diagnostic only: the decision is the
// function result above.
func denyReason(ctx context.Context, tx pgx.Tx, workspace string, ref Ref) string {
	var shareable, retired, hasShareUntilExpired bool
	err := tx.QueryRow(ctx, `SELECT workspace_shareable, retired_at IS NOT NULL, coalesce(shareable_until <= clock_timestamp(), false)
		FROM source_connections WHERE workspace_id=$1 AND source_id=$2`, workspace, ref.SourceID).Scan(&shareable, &retired, &hasShareUntilExpired)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "unregistered"
	case err != nil:
		return "unknown"
	case retired:
		return "retired"
	case !shareable:
		return "not-shareable"
	case hasShareUntilExpired:
		return "attestation-expired"
	}
	var state string
	var expired bool
	err = tx.QueryRow(ctx, `SELECT state, expires_at <= clock_timestamp() FROM source_access_state WHERE workspace_id=$1 AND source_id=$2`,
		workspace, ref.SourceID).Scan(&state, &expired)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "no-check"
	case err != nil:
		return "unknown"
	case state == "deny":
		return "denied"
	case state == "unknown":
		return "unknown"
	case expired:
		return "expired"
	}
	var tagged int
	err = tx.QueryRow(ctx, `SELECT coalesce((SELECT cardinality(o.authz_tags) FROM source_objects o
		WHERE o.workspace_id=c.workspace_id AND o.source_id=c.source_id AND o.location=$3), 0)
		FROM source_connections c WHERE c.workspace_id=$1 AND c.source_id=$2`, workspace, ref.SourceID, ref.Location).Scan(&tagged)
	switch {
	case err != nil:
		return "unknown"
	case tagged > 0:
		return "tag-mismatch"
	}
	return "deleted"
}

// State is a source's stored access row, for operators.
type State struct {
	SourceID    string
	State       string
	Reason      string
	Proof       string
	CheckedAt   time.Time
	ExpiresAt   time.Time
	Expired     bool
	LastError   string
	Failures    int
	Allowed     bool
	Version     int64
	ShareableOK bool
}

// automatedDenyReasons are the reason codes this service writes when it
// denies a whole source on its own: a provider denial, an expired
// attestation, withdrawn shareability, and a removed or re-identified source.
// A later successful check may lift them. Any other reason on a deny row was
// written by an operator and is lifted only by Store.Restore.
var automatedDenyReasons = []string{"provider-denied", "attestation-expired", "shareability-withdrawn", "source-removed", "identity-changed"}

func operatorHeld(state, reason string) bool {
	return state == "deny" && !slices.Contains(automatedDenyReasons, reason)
}

// SetAllowTx records a successful permission check. It never lifts a hold,
// and it never lifts an operator's whole-source revocation: on such a source
// it changes nothing and returns ErrOperatorRevoked.
func SetAllowTx(ctx context.Context, tx pgx.Tx, workspace, sourceID, proof, reason string, checked, expires time.Time) error {
	tag, err := tx.Exec(ctx, `INSERT INTO source_access_state(workspace_id,source_id,state,reason_code,proof,checked_at,expires_at,last_error_code,consecutive_failures,version,updated_at)
		VALUES($1,$2,'allow',$3,$4,$5,$6,'',0,1,$5)
		ON CONFLICT (workspace_id,source_id) DO UPDATE SET state='allow',reason_code=$3,proof=$4,checked_at=$5,expires_at=$6,last_error_code='',
		consecutive_failures=0,version=source_access_state.version+1,updated_at=$5
		WHERE NOT (source_access_state.state='deny' AND source_access_state.reason_code <> ALL($7::text[]))`,
		workspace, sourceID, reason, proof, checked, expires, automatedDenyReasons)
	if err != nil {
		return fmt.Errorf("record source access: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrOperatorRevoked
	}
	return nil
}

// NoteFailureTx records a failed check without changing what the last
// successful check proved. The state expires on its own at expires_at.
func NoteFailureTx(ctx context.Context, tx pgx.Tx, workspace, sourceID, code string, at time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE source_access_state SET last_error_code=$3,consecutive_failures=consecutive_failures+1,updated_at=$4
		WHERE workspace_id=$1 AND source_id=$2`, workspace, sourceID, code, at)
	if err != nil {
		return fmt.Errorf("record source access failure: %w", err)
	}
	return nil
}
