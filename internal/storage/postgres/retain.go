package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// EnforceRetention deletes sanitized operational rows older than the workspace
// retention window. Audit events are kept. Snapshot bodies are included in the
// deletion; they are never copied into Git by this function.
func (db *DB) EnforceRetention(ctx context.Context, workspaceID string) error {
	return db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		var active string
		var days int
		if err := tx.QueryRow(ctx, `SELECT published_sha,retention_days FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspaceID).Scan(&active, &days); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `WITH expired AS (
            DELETE FROM publication_candidates c WHERE c.workspace_id=$1 AND c.expires_at<clock_timestamp()
            AND NOT EXISTS (SELECT 1 FROM publication_operations o WHERE (o.workspace_id,o.id)=(c.workspace_id,c.operation_id)
              AND o.lease_until>clock_timestamp()) RETURNING id
        ) DELETE FROM knowledge_items k WHERE k.workspace_id=$1
          AND k.git_sha<>$2 AND k.git_sha IN (SELECT 'candidate:'||id::text FROM expired)`, workspaceID, active); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM trace_records WHERE workspace_id=$1 AND expires_at<=clock_timestamp()`, workspaceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM curator_payloads WHERE workspace_id=$1 AND expires_at<=clock_timestamp()`, workspaceID); err != nil {
			return err
		}
		if err := enforceExperienceRetention(ctx, tx, workspaceID); err != nil {
			return err
		}
		if err := enforceLearningRetention(ctx, tx, workspaceID, days); err != nil {
			return err
		}
		if err := enforceFeedbackRetention(ctx, tx, workspaceID, days); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM query_logs
			WHERE workspace_id = $1 AND created_at < now() - make_interval(days => $2)
		`, workspaceID, days); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM evidence_links
			WHERE snapshot_id IN (
				SELECT id FROM source_snapshots
				WHERE workspace_id = $1 AND observed_at < now() - make_interval(days => $2)
			)
		`, workspaceID, days); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
            UPDATE source_snapshots p SET content='' WHERE p.workspace_id=$1 AND p.content<>'' AND p.observed_at<now()-make_interval(days=>$2)
            AND EXISTS(SELECT 1 FROM attempt_evidence e WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id))
            AND NOT EXISTS(SELECT 1 FROM attempt_evidence e JOIN investigation_attempts a
                ON (a.workspace_id,a.id)=(e.workspace_id,e.attempt_id)
                WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id) AND a.state IN ('queued','running','review','parked'))
        `, workspaceID, days); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM source_snapshots p
            WHERE workspace_id = $1 AND observed_at < now() - make_interval(days => $2)
              AND NOT EXISTS (SELECT 1 FROM attempt_evidence e WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id))
		`, workspaceID, days); err != nil {
			return err
		}
		// KF-31. Sync run ledgers expire with the workspace retention. Change
		// records hold digests and codes, never content, and are kept four
		// times as long as the bodies so a digest receipt outlives its body.
		if _, err := tx.Exec(ctx, `DELETE FROM source_sync_runs WHERE workspace_id=$1 AND started_at < now() - make_interval(days => $2)`, workspaceID, days); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM source_changes WHERE workspace_id=$1 AND recorded_at < now() - make_interval(days => $2)`, workspaceID, days*4); err != nil {
			return err
		}
		// KF-33. Claims are derived from a release and rebuilt by a scan, so a
		// release that is no longer active loses them with the retention
		// window. Conflicts, withdrawals and lifecycle events are history, hold
		// codes and identifiers only, and are kept.
		if _, err := tx.Exec(ctx, `DELETE FROM knowledge_claims c WHERE c.workspace_id=$1 AND c.created_at < now() - make_interval(days => $2)
			AND NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.id=c.workspace_id AND w.active_release_id=c.release_id)`, workspaceID, days); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM webhook_deliveries d WHERE d.workspace_id=$1 AND d.received_at < now() - interval '30 days'
			AND NOT EXISTS (SELECT 1 FROM publication_operations o WHERE (o.workspace_id, o.delivery_id)=(d.workspace_id, d.delivery_id))`, workspaceID)
		return err
	})
}

// enforceExperienceRetention deletes expired sanitised experience content, its
// knowledge links (by cascade) and run summaries. Content-free receipts are kept
// until their own, longer expiry. The audit record carries counts only.
func enforceExperienceRetention(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	var removed [3]int64
	for i, table := range []string{"experience_events", "experience_run_summaries", "ingestion_receipts"} {
		tag, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE workspace_id=$1 AND expires_at<=clock_timestamp()`, workspaceID)
		if err != nil {
			return err
		}
		removed[i] = tag.RowsAffected()
	}
	if removed[0]+removed[1]+removed[2] == 0 {
		return nil
	}
	_, err := audit.Append(ctx, tx, workspaceID, audit.Event{
		Actor: "retention", Action: "retain-experience", ObjectType: "experience_events",
		Details: map[string]any{"events": removed[0], "run_summaries": removed[1], "receipts": removed[2]},
	})
	return err
}

// enforceFeedbackRetention removes the text of feedback past its expiry and keeps
// the row as a content-free receipt (ids, digest, timestamps, classification
// history). A receipt with no proposal link is deleted after a further
// retention period, which also deletes its classification rows. Nothing here
// resurrects or fabricates text. The audit record carries counts only.
func enforceFeedbackRetention(ctx context.Context, tx pgx.Tx, workspaceID string, days int) error {
	scrubbed, err := tx.Exec(ctx, `UPDATE feedback SET observation='', content_removed_at=clock_timestamp()
		WHERE workspace_id=$1 AND content_removed_at IS NULL AND expires_at IS NOT NULL AND expires_at<=clock_timestamp()`, workspaceID)
	if err != nil {
		return err
	}
	deleted, err := tx.Exec(ctx, `DELETE FROM feedback f WHERE f.workspace_id=$1 AND f.content_removed_at IS NOT NULL
		AND f.content_removed_at < clock_timestamp() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM proposal_feedback_links l WHERE (l.workspace_id,l.feedback_id)=(f.workspace_id,f.id))
		AND NOT EXISTS (SELECT 1 FROM attempt_feedback a WHERE (a.workspace_id,a.feedback_id)=(f.workspace_id,f.id))`, workspaceID, days)
	if err != nil {
		return err
	}
	if scrubbed.RowsAffected()+deleted.RowsAffected() == 0 {
		return nil
	}
	_, err = audit.Append(ctx, tx, workspaceID, audit.Event{
		Actor: "retention", Action: "retain-feedback", ObjectType: "feedback",
		Details: map[string]any{"text_removed": scrubbed.RowsAffected(), "receipts_deleted": deleted.RowsAffected()},
	})
	return err
}

// enforceLearningRetention deletes learning candidates that never produced a
// gap link once they have been idle for the workspace retention period. A
// candidate with a gap link is the receipt for that gap and is kept. Signals go
// with their candidate. The audit record carries counts only.
func enforceLearningRetention(ctx context.Context, tx pgx.Tx, workspaceID string, days int) error {
	tag, err := tx.Exec(ctx, `DELETE FROM learning_candidates c WHERE c.workspace_id=$1
		AND c.updated_at < now() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id))
		AND NOT EXISTS (SELECT 1 FROM learning_candidates n WHERE (n.workspace_id,n.prior_candidate_id)=(c.workspace_id,c.id))`, workspaceID, days)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, err = audit.Append(ctx, tx, workspaceID, audit.Event{
		Actor: "retention", Action: "retain-learning", ObjectType: "learning_candidates",
		Details: map[string]any{"candidates": tag.RowsAffected()},
	})
	return err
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
