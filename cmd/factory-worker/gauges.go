package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// publicationQueue is one reading of the bound workspace's publication queue.
type publicationQueue struct {
	depth  map[string]int64
	oldest float64
	// withheld is how many merged files the active release leaves out.
	withheld int64
}

// readPublicationQueue counts unfinished publication operations under the
// workspace's row-level security. It reads counts and one age only.
func readPublicationQueue(ctx context.Context, db *postgres.DB, workspace string) (publicationQueue, error) {
	q := publicationQueue{depth: map[string]int64{}}
	err := db.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT state, count(*),
				coalesce(extract(epoch FROM clock_timestamp() - min(created_at)), 0)::float8
			FROM publication_operations
			WHERE workspace_id = $1 AND state IN ('queued','validating','staged','held')
			GROUP BY state`, workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var state string
			var n int64
			var age float64
			if err := rows.Scan(&state, &n, &age); err != nil {
				return err
			}
			q.depth[state] = n
			if state != "held" && age > q.oldest {
				q.oldest = age
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT coalesce(jsonb_array_length(r.withheld), 0) FROM workspaces w JOIN publication_receipts r
			ON (r.workspace_id, r.candidate_id) = (w.id, w.active_publication_receipt_id) WHERE w.id = $1`, workspace).Scan(&q.withheld)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	return q, err
}

func (q publicationQueue) record() {
	for _, state := range telemetry.PublicationQueueStates() {
		telemetry.PublicationQueueDepth.Set(float64(q.depth[state]), state)
	}
	telemetry.PublicationQueueOldestSeconds.Set(q.oldest)
	telemetry.PublicationWithheld.Set(float64(q.withheld))
}

// samplePublicationQueue keeps the publication queue gauges current. A failed
// read leaves the previous values and is logged; the error carries no row
// data.
func samplePublicationQueue(ctx context.Context, log *slog.Logger, db *postgres.DB, workspace string, every time.Duration) {
	telemetry.Sample(ctx, every, func(ctx context.Context) {
		run, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		q, err := readPublicationQueue(run, db, workspace)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("publication queue sample incomplete", "err", err)
			}
			return
		}
		q.record()
	})
}
