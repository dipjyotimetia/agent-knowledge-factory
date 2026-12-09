package sources

import (
	"context"
	"log/slog"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/jackc/pgx/v5"
)

// recordSync counts one finished run and resamples the workspace's source
// access gauges. Labels are the provider, the outcome and the stable code,
// never a source id or a location.
func (s *Syncer) recordSync(ctx context.Context, sourceID string, res Result) {
	provider := ""
	if src, ok := s.source(sourceID); ok {
		provider = src.Provider
	}
	code := res.Code
	if code == "" {
		code = "none"
	}
	telemetry.SourceSyncRuns.Inc(provider, res.Outcome, code)
	if res.Rejected > 0 {
		telemetry.SourceObjectsRejected.Add(uint64(res.Rejected), provider)
	}
	dctx, cancel := detached(ctx)
	defer cancel()
	s.sampleAccess(dctx)
}

// sampleAccess sets the source access gauges from the database. A failure
// leaves the previous values and is logged.
func (s *Syncer) sampleAccess(ctx context.Context) {
	var denied, failures int64
	var expires float64
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `WITH src AS (
				SELECT c.source_id, c.shareable_until, source_access_allowed(c.workspace_id, c.source_id, '') AS allowed,
					a.expires_at, greatest(coalesce(a.consecutive_failures,0), coalesce(k.consecutive_failures,0)) AS failures
				FROM source_connections c
				LEFT JOIN source_access_state a ON (a.workspace_id,a.source_id)=(c.workspace_id,c.source_id)
				LEFT JOIN source_checkpoints k ON (k.workspace_id,k.source_id)=(c.workspace_id,c.source_id)
				WHERE c.workspace_id=$1 AND c.source_id IS NOT NULL AND c.workspace_shareable AND c.retired_at IS NULL)
			SELECT count(*) FILTER (WHERE NOT allowed), coalesce(max(failures),0),
				coalesce(extract(epoch FROM min(least(expires_at, shareable_until)) FILTER (WHERE allowed)),0)::float8
			FROM src`, s.Workspace).Scan(&denied, &failures, &expires)
	})
	if err != nil {
		slog.Default().WarnContext(ctx, "sample source access gauges", "err", err)
		return
	}
	telemetry.SourcesDenied.Set(float64(denied))
	telemetry.SourceMaxConsecutiveFailures.Set(float64(failures))
	telemetry.SourceAccessExpiresTimestamp.Set(expires)
}
