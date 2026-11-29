package sources

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Stable gate reasons returned by Gate.
const (
	GateRevoked      = "source-revoked"
	GateUnregistered = "source-unregistered"
)

// Gate decides whether a candidate tree that cites these resources may be
// published, evaluated or rolled back to. Every resource must resolve to a
// registered source and the shared permission decision must allow it. It
// returns an empty reason when all may be shared, otherwise a stable code.
// An unresolved resource is a denial: a citation the registry cannot name
// cannot be revoked later, so it is not accepted now.
func (s Store) Gate(ctx context.Context, resources []string) (string, error) {
	reason := ""
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		reason, err = GateTx(ctx, tx, s.Workspace, resources)
		return err
	})
	return reason, err
}

// GateTx is Gate inside the caller's transaction.
func GateTx(ctx context.Context, tx pgx.Tx, workspace string, resources []string) (string, error) {
	conns, err := loadConnections(ctx, tx, workspace, false)
	if err != nil {
		return "", err
	}
	known := func(source, location string) bool {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_objects WHERE workspace_id=$1 AND source_id=$2 AND location=$3)`,
			workspace, source, location).Scan(&ok)
		return err == nil && ok
	}
	checked := map[Ref]bool{}
	for _, resource := range resources {
		ref, ok := Resolve(resource, conns, known)
		if !ok {
			return GateUnregistered, nil
		}
		key := Ref{SourceID: ref.SourceID, Location: ref.Location}
		if checked[key] {
			continue
		}
		checked[key] = true
		d, err := DecideTx(ctx, tx, workspace, key)
		if err != nil {
			return "", err
		}
		if !d.Allowed {
			return GateRevoked, nil
		}
	}
	return "", nil
}

// LinksAllowedTx reports whether every link of a release may still be shared.
// Promotion calls it under the workspace lock, after the links are built.
func LinksAllowedTx(ctx context.Context, tx pgx.Tx, workspace, releaseID string) (bool, error) {
	var denied bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM knowledge_source_links l WHERE l.workspace_id=$1 AND l.release_id=$2
		AND NOT (l.link_state='active' AND source_access_allowed(l.workspace_id,l.source_id,l.location)))`, workspace, releaseID).Scan(&denied)
	return !denied, err
}
