package sources

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// EvidenceInput is one immutable version of one source object, as the
// curator's evidence path hands it over. SourceID is the configured source id
// and may be empty for evidence that has no registered source.
type EvidenceInput struct {
	SourceID       string
	Location       string
	Revision       string
	Digest         string
	Classification string
	Content        string
}

// EvidenceSnapshotTx stores one evidence version idempotently and returns the
// stored snapshot id. Identity is (workspace, connection, location, version).
// Two sources that expose the same path therefore never share a row, and the
// connection is the registered one, not a constant. A stored version is never
// updated: the same version with another digest, class or body is
// ErrVersionConflict. An emptied body (retention) is refilled only when the
// digest matches and no revocation purge happened.
func EvidenceSnapshotTx(ctx context.Context, tx pgx.Tx, workspace string, in EvidenceInput) (string, error) {
	class := in.Classification
	if class != "contract" && class != "policy" {
		class = "secondary"
	}
	var connection, sourceID *string
	if in.SourceID != "" {
		var id string
		err := tx.QueryRow(ctx, `SELECT id::text FROM source_connections WHERE workspace_id=$1 AND source_id=$2 AND retired_at IS NULL`, workspace, in.SourceID).Scan(&id)
		switch {
		case err == nil:
			connection, sourceID = &id, &in.SourceID
		case errors.Is(err, pgx.ErrNoRows):
			return "", ErrUnknownSource
		default:
			return "", fmt.Errorf("look up evidence source: %w", err)
		}
	}
	identity := "unregistered"
	if connection != nil {
		identity = "proven"
	}
	newID := uuid.NewString()
	var err error
	if connection != nil {
		_, err = tx.Exec(ctx, `INSERT INTO source_snapshots(id,workspace_id,connection_id,source_id,location,digest,revision,observed_at,content,classification,identity_state,fetched_at)
			VALUES($1,$2,$3::uuid,$4,$5,$6,$7,clock_timestamp(),$8,$9,$10,clock_timestamp())
			ON CONFLICT (workspace_id,connection_id,location,revision) WHERE connection_id IS NOT NULL DO NOTHING`,
			newID, workspace, *connection, *sourceID, in.Location, in.Digest, in.Revision, in.Content, class, identity)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO source_snapshots(id,workspace_id,location,digest,revision,observed_at,content,classification,identity_state)
			VALUES($1,$2,$3,$4,$5,clock_timestamp(),$6,$7,$8)
			ON CONFLICT (workspace_id,location,revision) WHERE connection_id IS NULL DO NOTHING`,
			newID, workspace, in.Location, in.Digest, in.Revision, in.Content, class, identity)
	}
	if err != nil {
		return "", fmt.Errorf("store evidence snapshot: %w", err)
	}
	var id, digest, storedClass, content string
	var purged *time.Time
	query := `SELECT id::text, digest, classification, content, purged_at FROM source_snapshots WHERE workspace_id=$1 AND location=$2 AND revision=$3 AND `
	args := []any{workspace, in.Location, in.Revision}
	if connection != nil {
		query += `connection_id=$4::uuid`
		args = append(args, *connection)
	} else {
		query += `connection_id IS NULL`
	}
	if err := tx.QueryRow(ctx, query, args...).Scan(&id, &digest, &storedClass, &content, &purged); err != nil {
		return "", fmt.Errorf("read evidence snapshot: %w", err)
	}
	if digest != in.Digest || storedClass != class {
		return "", ErrVersionConflict
	}
	switch {
	case content == "" && purged == nil:
		if _, err := tx.Exec(ctx, `UPDATE source_snapshots SET content=$3 WHERE workspace_id=$1 AND id=$2`, workspace, id, in.Content); err != nil {
			return "", fmt.Errorf("refill evidence snapshot: %w", err)
		}
	case content != "" && content != in.Content:
		return "", ErrVersionConflict
	}
	return id, nil
}
