package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// backlogCap bounds each count, so a large backlog costs no more to report
// than a cap's worth of index entries.
const backlogCap = 10000

// Backlog is the queued work of one workspace that only a worker drains.
// Counts stop at backlogCap; an age is zero when nothing waits.
type Backlog struct {
	QueuedInvestigations int
	OldestInvestigation  time.Duration
	PendingPublications  int
	OldestPublication    time.Duration
	PendingSourceSyncs   int
	OldestSourceSync     time.Duration
	CountCap             int
}

// Backlog reads the workspace's queued investigations, pending publication
// operations and pending source syncs, with the age of the oldest of each,
// under row-level security.
func (db *DB) Backlog(ctx context.Context, workspaceID string) (Backlog, error) {
	out := Backlog{CountCap: backlogCap}
	var invAge, pubAge, syncAge float64
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM (SELECT 1 FROM investigation_attempts
				WHERE workspace_id = $1 AND state = 'queued' LIMIT $2) q),
			COALESCE((SELECT extract(epoch FROM now() - min(created_at)) FROM investigation_attempts
				WHERE workspace_id = $1 AND state = 'queued'), 0)::float8,
			(SELECT count(*) FROM (SELECT 1 FROM publication_operations
				WHERE workspace_id = $1 AND state IN ('queued', 'validating', 'staged') LIMIT $2) p),
			COALESCE((SELECT extract(epoch FROM now() - min(created_at)) FROM publication_operations
				WHERE workspace_id = $1 AND state IN ('queued', 'validating', 'staged')), 0)::float8,
			(SELECT count(*) FROM (SELECT 1 FROM source_sync_requests
				WHERE workspace_id = $1 AND state = 'pending' LIMIT $2) s),
			COALESCE((SELECT extract(epoch FROM now() - min(created_at)) FROM source_sync_requests
				WHERE workspace_id = $1 AND state = 'pending'), 0)::float8`,
			workspaceID, backlogCap).Scan(&out.QueuedInvestigations, &invAge, &out.PendingPublications, &pubAge,
			&out.PendingSourceSyncs, &syncAge)
	})
	if err != nil {
		return Backlog{}, fmt.Errorf("backlog: %w", err)
	}
	out.OldestInvestigation = seconds(invAge)
	out.OldestPublication = seconds(pubAge)
	out.OldestSourceSync = seconds(syncAge)
	return out, nil
}

func seconds(s float64) time.Duration {
	if s <= 0 {
		return 0
	}
	return time.Duration(s * float64(time.Second)).Truncate(time.Second)
}
