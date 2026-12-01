package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// RetentionOptions bounds one retention pass. BatchSize defaults to 1000.
// Heartbeat runs after each batch and must be safe to call with no activity.
type RetentionOptions struct {
	BatchSize int
	Heartbeat func()
}

// EnforceRetention deletes sanitized operational rows older than the workspace
// retention window. Audit events are kept. The workspace row is locked only
// long enough to read the published SHA and the retention window. Each delete
// then runs in its own batch transaction.
func (db *DB) EnforceRetention(ctx context.Context, workspaceID string, option ...RetentionOptions) (err error) {
	var opts RetentionOptions
	if len(option) > 0 {
		opts = option[0]
	}
	defer func() {
		result := "ok"
		if err != nil {
			result = "error"
		}
		telemetry.RetentionRuns.Inc(result)
	}()
	if opts.BatchSize <= 0 {
		opts.BatchSize = 1000
	}
	var active string
	var days int
	if err = db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT published_sha,retention_days FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspaceID).Scan(&active, &days)
	}); err != nil {
		return err
	}
	if err = db.deleteCandidates(ctx, workspaceID, active, opts); err != nil {
		return err
	}
	statements := []struct {
		table, query string
		args         []any
	}{
		{"trace_records", `DELETE FROM trace_records WHERE ctid IN (SELECT ctid FROM trace_records WHERE workspace_id=$1 AND expires_at<=clock_timestamp() LIMIT $2)`, []any{workspaceID}},
		{"curator_payloads", `DELETE FROM curator_payloads WHERE ctid IN (SELECT ctid FROM curator_payloads WHERE workspace_id=$1 AND expires_at<=clock_timestamp() LIMIT $2)`, []any{workspaceID}},
		{"query_logs", `DELETE FROM query_logs WHERE ctid IN (SELECT ctid FROM query_logs WHERE workspace_id=$1 AND created_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, days}},
		{"evidence_links", `DELETE FROM evidence_links WHERE ctid IN (SELECT ctid FROM evidence_links WHERE snapshot_id IN (SELECT id FROM source_snapshots WHERE workspace_id=$1 AND observed_at < now() - make_interval(days => $2)) LIMIT $3)`, []any{workspaceID, days}},
		{"source_sync_runs", `DELETE FROM source_sync_runs WHERE ctid IN (SELECT ctid FROM source_sync_runs WHERE workspace_id=$1 AND started_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, days}},
		{"source_changes", `DELETE FROM source_changes WHERE ctid IN (SELECT ctid FROM source_changes WHERE workspace_id=$1 AND recorded_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, days * 4}},
		{"knowledge_claims", `DELETE FROM knowledge_claims c WHERE c.ctid IN (SELECT c.ctid FROM knowledge_claims c WHERE c.workspace_id=$1 AND c.created_at < now() - make_interval(days => $2) AND NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.id=c.workspace_id AND w.active_release_id=c.release_id) LIMIT $3)`, []any{workspaceID, days}},
		{"webhook_deliveries", `DELETE FROM webhook_deliveries d WHERE d.ctid IN (SELECT d.ctid FROM webhook_deliveries d WHERE d.workspace_id=$1 AND d.received_at < now() - interval '30 days' AND NOT EXISTS (SELECT 1 FROM publication_operations o WHERE (o.workspace_id, o.delivery_id)=(d.workspace_id, d.delivery_id)) LIMIT $2)`, []any{workspaceID}},
	}
	for _, statement := range statements {
		if err = db.deleteInBatches(ctx, workspaceID, statement.table, statement.query, opts, statement.args...); err != nil {
			return err
		}
	}
	if err = db.scrubSnapshots(ctx, workspaceID, days, opts); err != nil {
		return err
	}
	if err = db.deleteInBatches(ctx, workspaceID, "source_snapshots", `DELETE FROM source_snapshots p WHERE p.ctid IN (
		SELECT p.ctid FROM source_snapshots p WHERE workspace_id=$1 AND observed_at < now() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM attempt_evidence e WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id)) LIMIT $3)`, opts, workspaceID, days); err != nil {
		return err
	}
	if err = enforceExperienceRetention(ctx, db, workspaceID, opts); err != nil {
		return err
	}
	if err = enforceLearningRetention(ctx, db, workspaceID, days, opts); err != nil {
		return err
	}
	return enforceFeedbackRetention(ctx, db, workspaceID, days, opts)
}

func (db *DB) beat(opts RetentionOptions) {
	if opts.Heartbeat != nil {
		opts.Heartbeat()
	}
}

func (db *DB) deleteInBatches(ctx context.Context, workspaceID, table, query string, opts RetentionOptions, args ...any) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var n int64
		err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, query, append(args, opts.BatchSize)...)
			if err != nil {
				return err
			}
			n = tag.RowsAffected()
			return nil
		})
		if err != nil {
			return err
		}
		if n > 0 {
			telemetry.RetentionRowsDeleted.Add(uint64(n), table)
		}
		db.beat(opts)
		if n < int64(opts.BatchSize) {
			return nil
		}
	}
}

func (db *DB) deleteCandidates(ctx context.Context, workspaceID, active string, opts RetentionOptions) error {
	query := `WITH expired AS (
		DELETE FROM publication_candidates c WHERE c.ctid IN (
			SELECT ctid FROM publication_candidates WHERE workspace_id=$1 AND expires_at<clock_timestamp()
			AND NOT EXISTS (SELECT 1 FROM publication_operations o WHERE (o.workspace_id,o.id)=(c.workspace_id,c.operation_id)
				AND o.lease_until>clock_timestamp())
			LIMIT $3)
		RETURNING id
	), removed AS (
		DELETE FROM knowledge_items k WHERE k.workspace_id=$1 AND k.git_sha<>$2
			AND k.git_sha IN (SELECT 'candidate:'||id::text FROM expired)
		RETURNING k.git_sha
	)
	SELECT (SELECT count(*) FROM expired), (SELECT count(*) FROM removed)`
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var candidates, items int64
		err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, query, workspaceID, active, opts.BatchSize).Scan(&candidates, &items)
		})
		if err != nil {
			return err
		}
		if candidates > 0 {
			telemetry.RetentionRowsDeleted.Add(uint64(candidates), "publication_candidates")
		}
		if items > 0 {
			telemetry.RetentionRowsDeleted.Add(uint64(items), "knowledge_items")
		}
		db.beat(opts)
		if candidates < int64(opts.BatchSize) {
			return nil
		}
	}
}

func (db *DB) scrubSnapshots(ctx context.Context, workspaceID string, days int, opts RetentionOptions) error {
	query := `UPDATE source_snapshots p SET content='' WHERE p.ctid IN (
		SELECT p.ctid FROM source_snapshots p WHERE p.workspace_id=$1 AND p.content<>'' AND p.observed_at<now()-make_interval(days=>$2)
		AND EXISTS(SELECT 1 FROM attempt_evidence e WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id))
		AND NOT EXISTS(SELECT 1 FROM attempt_evidence e JOIN investigation_attempts a
			ON (a.workspace_id,a.id)=(e.workspace_id,e.attempt_id)
			WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id) AND a.state IN ('queued','running','review','parked'))
		LIMIT $3)`
	return db.deleteInBatches(ctx, workspaceID, "source_snapshots", query, opts, workspaceID, days)
}

// enforceExperienceRetention deletes expired sanitised experience content, its
// knowledge links (by cascade) and run summaries. Content-free receipts are kept
// until their own, longer expiry. The audit record carries counts only.
func enforceExperienceRetention(ctx context.Context, db *DB, workspaceID string, opts RetentionOptions) error {
	var removed [3]int64
	for i, table := range []string{"experience_events", "experience_run_summaries", "ingestion_receipts"} {
		before := telemetry.RetentionRowsDeleted.Value(table)
		if err := db.deleteInBatches(ctx, workspaceID, table, `DELETE FROM `+table+` WHERE ctid IN (SELECT ctid FROM `+table+` WHERE workspace_id=$1 AND expires_at<=clock_timestamp() LIMIT $2)`, opts, workspaceID); err != nil {
			return err
		}
		removed[i] = int64(telemetry.RetentionRowsDeleted.Value(table) - before)
	}
	if removed[0]+removed[1]+removed[2] == 0 {
		return nil
	}
	return db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, workspaceID, audit.Event{
			Actor: "retention", Action: "retain-experience", ObjectType: "experience_events",
			Details: map[string]any{"events": removed[0], "run_summaries": removed[1], "receipts": removed[2]},
		})
		return err
	})
}

// enforceFeedbackRetention removes the text of feedback past its expiry and keeps
// the row as a content-free receipt (ids, digest, timestamps, classification
// history). A receipt with no proposal link is deleted after a further
// retention period, which also deletes its classification rows. Nothing here
// resurrects or fabricates text. The audit record carries counts only.
func enforceFeedbackRetention(ctx context.Context, db *DB, workspaceID string, days int, opts RetentionOptions) error {
	var scrubbed int64
	for {
		var n int64
		err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE feedback SET observation='', content_removed_at=clock_timestamp() WHERE ctid IN (
				SELECT ctid FROM feedback WHERE workspace_id=$1 AND content_removed_at IS NULL AND expires_at IS NOT NULL AND expires_at<=clock_timestamp() LIMIT $2)`, workspaceID, opts.BatchSize)
			if err != nil {
				return err
			}
			n = tag.RowsAffected()
			return nil
		})
		if err != nil {
			return err
		}
		scrubbed += n
		db.beat(opts)
		if n < int64(opts.BatchSize) {
			break
		}
	}
	before := telemetry.RetentionRowsDeleted.Value("feedback")
	if err := db.deleteInBatches(ctx, workspaceID, "feedback", `DELETE FROM feedback f WHERE f.ctid IN (
		SELECT f.ctid FROM feedback f WHERE f.workspace_id=$1 AND f.content_removed_at IS NOT NULL
		AND f.content_removed_at < clock_timestamp() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM proposal_feedback_links l WHERE (l.workspace_id,l.feedback_id)=(f.workspace_id,f.id))
		AND NOT EXISTS (SELECT 1 FROM attempt_feedback a WHERE (a.workspace_id,a.feedback_id)=(f.workspace_id,f.id))
		LIMIT $3)`, opts, workspaceID, days); err != nil {
		return err
	}
	deleted := int64(telemetry.RetentionRowsDeleted.Value("feedback") - before)
	if scrubbed+deleted == 0 {
		return nil
	}
	return db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, workspaceID, audit.Event{
			Actor: "retention", Action: "retain-feedback", ObjectType: "feedback",
			Details: map[string]any{"text_removed": scrubbed, "receipts_deleted": deleted},
		})
		return err
	})
}

// enforceLearningRetention deletes learning candidates that never produced a
// gap link once they have been idle for the workspace retention period. A
// candidate with a gap link is the receipt for that gap and is kept. Signals go
// with their candidate. The audit record carries counts only.
func enforceLearningRetention(ctx context.Context, db *DB, workspaceID string, days int, opts RetentionOptions) error {
	before := telemetry.RetentionRowsDeleted.Value("learning_candidates")
	err := db.deleteInBatches(ctx, workspaceID, "learning_candidates", `DELETE FROM learning_candidates c WHERE c.ctid IN (
		SELECT c.ctid FROM learning_candidates c WHERE c.workspace_id=$1
		AND c.updated_at < now() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id))
		AND NOT EXISTS (SELECT 1 FROM learning_candidates n WHERE (n.workspace_id,n.prior_candidate_id)=(c.workspace_id,c.id))
		LIMIT $3)`, opts, workspaceID, days)
	if err != nil {
		return err
	}
	n := telemetry.RetentionRowsDeleted.Value("learning_candidates") - before
	if n == 0 {
		return nil
	}
	return db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, workspaceID, audit.Event{
			Actor: "retention", Action: "retain-learning", ObjectType: "learning_candidates",
			Details: map[string]any{"candidates": n},
		})
		return err
	})
}

// Export returns gap and proposal metadata. Snapshot bodies are omitted.
// The payload is rejected if a secret pattern is still present.
func (db *DB) Export(ctx context.Context, workspaceID string) ([]byte, error) {
	var payload []byte
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, state, category, summary FROM gap_reports ORDER BY created_at
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var gaps []map[string]string
		for rows.Next() {
			var id, state, category, summary string
			if err := rows.Scan(&id, &state, &category, &summary); err != nil {
				return err
			}
			gaps = append(gaps, map[string]string{"id": id, "state": state, "category": category, "summary": summary})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal(map[string]any{"gaps": gaps})
		if err != nil {
			return err
		}
		if policy.Redact(string(raw)) == "[redacted]" {
			return fmt.Errorf("export contained a secret and was refused")
		}
		payload = raw
		return nil
	})
	return payload, err
}
