package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// RetentionOptions bounds one retention pass. BatchSize defaults to 1000.
// Heartbeat runs after each batch and must be safe to call with no activity.
// Policy overrides DB.Retention for this pass when set.
type RetentionOptions struct {
	BatchSize int
	Heartbeat func()
	Policy    *RetentionPolicy
}

// ErrLegalHold is returned by an operation that a workspace legal hold
// suspends, such as erasure. Retention itself returns nil under a hold.
var ErrLegalHold = errors.New("the workspace is under a legal hold")

// errHeld stops a retention pass when a legal hold is found set by the
// per-batch re-check. EnforceRetention reports it as the legal-hold result and
// returns nil.
var errHeld = errors.New("retention stopped: the workspace is under a legal hold")

// retentionAuditTimeout bounds the audit transaction that records what a pass
// deleted, including a pass whose context was cancelled.
const retentionAuditTimeout = 10 * time.Second

// holdCheck re-reads the legal hold at the start of a retention batch
// transaction and returns errHeld when it is set. FOR KEY SHARE conflicts with
// the FOR UPDATE that SetLegalHold takes, so a hold and a batch serialise: a
// hold committed before the batch reads it stops the batch, and a hold placed
// while the batch runs waits for it and stops the next one. It does not block
// the FOR NO KEY UPDATE that promotion and release pruning take.
func holdCheck(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	var legal bool
	if err := tx.QueryRow(ctx, `SELECT legal_hold FROM workspaces WHERE id=$1 FOR KEY SHARE`, workspaceID).Scan(&legal); err != nil {
		return fmt.Errorf("re-check legal hold: %w", err)
	}
	if legal {
		return errHeld
	}
	return nil
}

// auditRetention appends the retention audit event of one class when the
// class removed anything, including when batchErr reports that the class
// stopped partway: rows from committed batches are gone and must be recorded.
// The audit transaction ignores the caller's cancellation so a cancelled pass
// still records what it did. The result is batchErr joined with any audit
// error.
func (db *DB) auditRetention(ctx context.Context, workspaceID string, removed int64, batchErr error, action, objectType string, details map[string]any) error {
	if removed == 0 {
		return batchErr
	}
	if batchErr != nil {
		details["partial"] = true
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), retentionAuditTimeout)
	defer cancel()
	event := audit.Event{Actor: "retention", Action: action, ObjectType: objectType, Details: details}
	auditErr := db.WithWorkspace(actx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, workspaceID, event)
		return err
	})
	if auditErr == nil {
		return batchErr
	}
	auditErr = fmt.Errorf("audit %s: %w", event.Action, auditErr)
	if errors.Is(batchErr, errHeld) {
		// A hold is not a failure, but a lost audit record is.
		return auditErr
	}
	return errors.Join(batchErr, auditErr)
}

// EnforceRetention deletes sanitized operational rows older than their class
// retention window (RetentionPolicy, falling back to the workspace
// retention_days). Audit events, receipts and the rows a gate or receipt
// relies on are kept. A workspace under a legal hold is skipped entirely.
// The workspace row is locked only long enough to read the published SHA,
// the window and the holds. Each delete then runs in its own batch
// transaction, which re-checks the legal hold first, so a hold placed during
// the pass stops it at the next batch. What a class removed is audited even
// when the pass stops partway.
// The zero RetentionOptions applies DB.Retention with the default batch size.
func (db *DB) EnforceRetention(ctx context.Context, workspaceID string, opts RetentionOptions) (err error) {
	result := "ok"
	defer func() {
		if err != nil {
			result = "error"
		}
		telemetry.RetentionRuns.Inc(result)
	}()
	if opts.BatchSize <= 0 {
		opts.BatchSize = 1000
	}
	retention := db.Retention
	if opts.Policy != nil {
		retention = *opts.Policy
	}
	if err = retention.Validate(); err != nil {
		return fmt.Errorf("retention policy: %w", err)
	}
	var active string
	var days int
	var legalHold, publicationHold bool
	if err = db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT published_sha,retention_days,legal_hold,publication_hold FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspaceID).
			Scan(&active, &days, &legalHold, &publicationHold)
	}); err != nil {
		return fmt.Errorf("read workspace retention: %w", err)
	}
	if legalHold {
		// A legal hold suspends every retention delete, including the
		// expiry-based ones. The hold itself is audited, not each pass.
		result = "legal-hold"
		return nil
	}
	err = db.retain(ctx, workspaceID, active, days, publicationHold, retention, opts)
	if errors.Is(err, errHeld) {
		// A hold placed during the pass stopped it at the next batch.
		result = "legal-hold"
		return nil
	}
	return err
}

// retain runs the deletes of one retention pass. Every batch transaction
// re-checks the legal hold first (holdCheck) and the pass stops with errHeld
// when it is set.
func (db *DB) retain(ctx context.Context, workspaceID, active string, days int, publicationHold bool, retention RetentionPolicy, opts RetentionOptions) (err error) {
	d := func(class string) int { return retention.Days(class, days) }
	if err = db.deleteCandidates(ctx, workspaceID, active, opts); err != nil {
		return err
	}
	statements := []struct {
		table, query string
		args         []any
	}{
		{"trace_records", `DELETE FROM trace_records WHERE ctid IN (SELECT ctid FROM trace_records WHERE workspace_id=$1
			AND (expires_at<=clock_timestamp() OR ($2>0 AND created_at < now() - make_interval(days => $2))) LIMIT $3)`, []any{workspaceID, retention.override(ClassTraces)}},
		{"curator_payloads", `DELETE FROM curator_payloads p WHERE p.ctid IN (SELECT p.ctid FROM curator_payloads p WHERE p.workspace_id=$1
			AND (p.expires_at<=clock_timestamp() OR ($2>0 AND EXISTS (SELECT 1 FROM curator_actions a
				WHERE (a.workspace_id,a.attempt_id,a.seq)=(p.workspace_id,p.attempt_id,p.seq) AND a.created_at < now() - make_interval(days => $2)))) LIMIT $3)`,
			[]any{workspaceID, retention.override(ClassCuratorPayloads)}},
		{"query_logs", `DELETE FROM query_logs WHERE ctid IN (SELECT ctid FROM query_logs WHERE workspace_id=$1 AND created_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, d(ClassQueryLogs)}},
		{"evidence_links", `DELETE FROM evidence_links WHERE ctid IN (SELECT ctid FROM evidence_links WHERE snapshot_id IN (SELECT id FROM source_snapshots WHERE workspace_id=$1 AND observed_at < now() - make_interval(days => $2)) LIMIT $3)`, []any{workspaceID, d(ClassSnapshots)}},
		{"source_sync_runs", `DELETE FROM source_sync_runs WHERE ctid IN (SELECT ctid FROM source_sync_runs WHERE workspace_id=$1 AND started_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, d(ClassSourceSyncRuns)}},
		{"source_changes", `DELETE FROM source_changes WHERE ctid IN (SELECT ctid FROM source_changes WHERE workspace_id=$1 AND recorded_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, d(ClassSourceChanges)}},
		{"knowledge_claims", `DELETE FROM knowledge_claims c WHERE c.ctid IN (SELECT c.ctid FROM knowledge_claims c WHERE c.workspace_id=$1 AND c.created_at < now() - make_interval(days => $2) AND NOT EXISTS (SELECT 1 FROM workspaces w WHERE w.id=c.workspace_id AND w.active_release_id=c.release_id) LIMIT $3)`, []any{workspaceID, d(ClassClaims)}},
		// Finished publication operations are an unbounded queue history. One
		// with a receipt or a candidate is kept: the receipt is the evidence a
		// release was gated, and it references the operation. 'held' is
		// finished too: promotion was refused by a hold, and a resume enqueues
		// a new operation.
		{"publication_operations", `DELETE FROM publication_operations o WHERE o.ctid IN (SELECT o.ctid FROM publication_operations o WHERE o.workspace_id=$1
			AND o.state IN ('rejected','promoted','superseded','held') AND o.created_at < now() - make_interval(days => $2)
			AND NOT EXISTS (SELECT 1 FROM publication_receipts r WHERE (r.workspace_id,r.operation_id)=(o.workspace_id,o.id))
			AND NOT EXISTS (SELECT 1 FROM publication_candidates c WHERE (c.workspace_id,c.operation_id)=(o.workspace_id,o.id)) LIMIT $3)`, []any{workspaceID, d(ClassOperations)}},
		{"webhook_deliveries", `DELETE FROM webhook_deliveries d WHERE d.ctid IN (SELECT d.ctid FROM webhook_deliveries d WHERE d.workspace_id=$1 AND d.received_at < now() - make_interval(days => $2) AND NOT EXISTS (SELECT 1 FROM publication_operations o WHERE (o.workspace_id, o.delivery_id)=(d.workspace_id, d.delivery_id)) LIMIT $3)`, []any{workspaceID, d(ClassWebhookDeliveries)}},
		// A source webhook receipt only deduplicates provider retries, which
		// arrive within hours. A done sync request has been consumed.
		{"source_webhook_receipts", `DELETE FROM source_webhook_receipts WHERE ctid IN (SELECT ctid FROM source_webhook_receipts WHERE workspace_id=$1 AND received_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, d(ClassWebhookReceipts)}},
		{"source_sync_requests", `DELETE FROM source_sync_requests WHERE ctid IN (SELECT ctid FROM source_sync_requests WHERE workspace_id=$1 AND state='done' AND created_at < now() - make_interval(days => $2) LIMIT $3)`, []any{workspaceID, d(ClassSyncRequests)}},
	}
	for _, statement := range statements {
		if _, err = db.deleteInBatches(ctx, workspaceID, statement.table, statement.query, opts, statement.args...); err != nil {
			return err
		}
	}
	snapshotDays := d(ClassSnapshots)
	if err = db.scrubSnapshots(ctx, workspaceID, snapshotDays, opts); err != nil {
		return err
	}
	if _, err = db.deleteInBatches(ctx, workspaceID, "source_snapshots", `DELETE FROM source_snapshots p WHERE p.ctid IN (
		SELECT p.ctid FROM source_snapshots p WHERE workspace_id=$1 AND observed_at < now() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM attempt_evidence e WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id))
		AND NOT EXISTS (SELECT 1 FROM knowledge_source_links l WHERE (l.workspace_id,l.snapshot_id)=(p.workspace_id,p.id))
		AND NOT `+currentSnapshot+` LIMIT $3)`, opts, workspaceID, snapshotDays); err != nil {
		return err
	}
	if err = enforceExperienceRetention(ctx, db, workspaceID, retention.override(ClassExperience), opts); err != nil {
		return err
	}
	if err = enforceLearningRetention(ctx, db, workspaceID, d(ClassLearning), opts); err != nil {
		return err
	}
	if err = enforceFeedbackRetention(ctx, db, workspaceID, d(ClassFeedback), retention.override(ClassFeedback), opts); err != nil {
		return err
	}
	if !retention.DisableReleasePruning && !publicationHold {
		// A held workspace is in an incident: every installed release stays a
		// rollback candidate until the operator resumes.
		if err = db.pruneReleases(ctx, workspaceID, retention.keep(), opts); err != nil {
			return err
		}
	}
	if !retention.DisableEmbeddingPurge {
		if err = db.purgeEmbeddings(ctx, workspaceID, opts); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) beat(opts RetentionOptions) {
	if opts.Heartbeat != nil {
		opts.Heartbeat()
	}
}

func (db *DB) deleteInBatches(ctx context.Context, workspaceID, table, query string, opts RetentionOptions, args ...any) (int64, error) {
	return db.inBatches(ctx, workspaceID, table, table, query, opts, args...)
}

// inBatches runs query in batches until a batch affects fewer than
// opts.BatchSize rows. Affected rows count toward RetentionRowsDeleted under
// metric; an empty metric counts nothing, for statements that do not delete.
func (db *DB) inBatches(ctx context.Context, workspaceID, table, metric, query string, opts RetentionOptions, args ...any) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		var n int64
		err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
			if err := holdCheck(ctx, tx, workspaceID); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, query, append(args, opts.BatchSize)...)
			if err != nil {
				return fmt.Errorf("retain %s: %w", table, err)
			}
			n = tag.RowsAffected()
			return nil
		})
		if err != nil {
			return total, err
		}
		total += n
		if n > 0 && metric != "" {
			telemetry.RetentionRowsDeleted.Add(uint64(n), metric)
		}
		db.beat(opts)
		if n < int64(opts.BatchSize) {
			return total, nil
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
			if err := holdCheck(ctx, tx, workspaceID); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, query, workspaceID, active, opts.BatchSize).Scan(&candidates, &items); err != nil {
				return fmt.Errorf("retain publication_candidates: %w", err)
			}
			return nil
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

// currentSnapshot is true for the version a live source object holds now. It
// is not history: the release gate reads it to check what a page cites, and a
// sync would only fetch it again. Retention starts when a newer version
// replaces it, or the object is deleted or revoked.
const currentSnapshot = `EXISTS (SELECT 1 FROM source_objects o JOIN source_connections c ON (c.workspace_id,c.source_id)=(o.workspace_id,o.source_id)
	WHERE (o.workspace_id,o.snapshot_id)=(p.workspace_id,p.id) AND o.state='active' AND c.retired_at IS NULL)`

// scrubSnapshots empties expired source text and keeps the row while an
// attempt or an installed release still refers to it, so the version a page
// cites stays provable by its digest after its text is gone.
func (db *DB) scrubSnapshots(ctx context.Context, workspaceID string, days int, opts RetentionOptions) error {
	query := `UPDATE source_snapshots p SET content='' WHERE p.ctid IN (
		SELECT p.ctid FROM source_snapshots p WHERE p.workspace_id=$1 AND p.content<>'' AND p.observed_at<now()-make_interval(days=>$2)
		AND NOT ` + currentSnapshot + `
		AND (EXISTS(SELECT 1 FROM attempt_evidence e WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id))
			OR EXISTS(SELECT 1 FROM knowledge_source_links l WHERE (l.workspace_id,l.snapshot_id)=(p.workspace_id,p.id)))
		AND NOT EXISTS(SELECT 1 FROM attempt_evidence e JOIN investigation_attempts a
			ON (a.workspace_id,a.id)=(e.workspace_id,e.attempt_id)
			WHERE (e.workspace_id,e.snapshot_id)=(p.workspace_id,p.id) AND a.state IN ('queued','running','review','parked'))
		LIMIT $3)`
	// A scrub keeps the row, so it is not counted as a deleted row.
	_, err := db.inBatches(ctx, workspaceID, "source_snapshots", "", query, opts, workspaceID, days)
	return err
}

// enforceExperienceRetention deletes expired sanitised experience content, its
// knowledge links (by cascade) and run summaries. Content-free receipts are kept
// until their own, longer expiry. A class override shortens content retention
// only. The audit record carries counts only.
func enforceExperienceRetention(ctx context.Context, db *DB, workspaceID string, override int, opts RetentionOptions) (err error) {
	var removed [3]int64
	created := map[string]string{"experience_events": "received_at", "experience_run_summaries": "created_at"}
	for i, table := range []string{"experience_events", "experience_run_summaries", "ingestion_receipts"} {
		query := `DELETE FROM ` + table + ` WHERE ctid IN (SELECT ctid FROM ` + table + ` WHERE workspace_id=$1 AND expires_at<=clock_timestamp() LIMIT $2)`
		args := []any{workspaceID}
		if column, ok := created[table]; ok && override > 0 {
			query = `DELETE FROM ` + table + ` WHERE ctid IN (SELECT ctid FROM ` + table + ` WHERE workspace_id=$1
				AND (expires_at<=clock_timestamp() OR ` + column + ` < now() - make_interval(days => $2)) LIMIT $3)`
			args = append(args, override)
		}
		var n int64
		n, err = db.deleteInBatches(ctx, workspaceID, table, query, opts, args...)
		removed[i] = n
		if err != nil {
			break
		}
	}
	return db.auditRetention(ctx, workspaceID, removed[0]+removed[1]+removed[2], err, "retain-experience", "experience_events",
		map[string]any{"events": removed[0], "run_summaries": removed[1], "receipts": removed[2]})
}

// enforceFeedbackRetention removes the text of feedback past its expiry (or
// past the class override, whichever is first) and keeps the row as a
// content-free receipt (ids, digest, timestamps, classification history). A
// receipt with no proposal link is deleted after a further retention period,
// which also deletes its classification rows. Nothing here resurrects or
// fabricates text. The audit record carries counts only.
func enforceFeedbackRetention(ctx context.Context, db *DB, workspaceID string, days, override int, opts RetentionOptions) error {
	var scrubbed, deleted int64
	err := db.scrubFeedback(ctx, workspaceID, override, opts, &scrubbed)
	if err == nil {
		deleted, err = db.deleteInBatches(ctx, workspaceID, "feedback", `DELETE FROM feedback f WHERE f.ctid IN (
		SELECT f.ctid FROM feedback f WHERE f.workspace_id=$1 AND f.content_removed_at IS NOT NULL
		AND f.content_removed_at < clock_timestamp() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM proposal_feedback_links l WHERE (l.workspace_id,l.feedback_id)=(f.workspace_id,f.id))
		AND NOT EXISTS (SELECT 1 FROM attempt_feedback a WHERE (a.workspace_id,a.feedback_id)=(f.workspace_id,f.id))
		LIMIT $3)`, opts, workspaceID, days)
	}
	return db.auditRetention(ctx, workspaceID, scrubbed+deleted, err, "retain-feedback", "feedback",
		map[string]any{"text_removed": scrubbed, "receipts_deleted": deleted})
}

// scrubFeedback removes expired feedback text in batches, adding the rows of
// each committed batch to *scrubbed.
func (db *DB) scrubFeedback(ctx context.Context, workspaceID string, override int, opts RetentionOptions, scrubbed *int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var n int64
		err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
			if err := holdCheck(ctx, tx, workspaceID); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE feedback SET observation='', content_removed_at=clock_timestamp() WHERE ctid IN (
				SELECT ctid FROM feedback WHERE workspace_id=$1 AND content_removed_at IS NULL
				AND ((expires_at IS NOT NULL AND expires_at<=clock_timestamp()) OR ($3>0 AND created_at < now() - make_interval(days => $3))) LIMIT $2)`,
				workspaceID, opts.BatchSize, override)
			if err != nil {
				return fmt.Errorf("retain feedback text: %w", err)
			}
			n = tag.RowsAffected()
			return nil
		})
		if err != nil {
			return err
		}
		*scrubbed += n
		db.beat(opts)
		if n < int64(opts.BatchSize) {
			return nil
		}
	}
}

// enforceLearningRetention deletes learning candidates that never produced a
// gap link once they have been idle for the workspace retention period. A
// candidate with a gap link is the receipt for that gap and is kept. Signals go
// with their candidate. The audit record carries counts only.
func enforceLearningRetention(ctx context.Context, db *DB, workspaceID string, days int, opts RetentionOptions) error {
	n, err := db.deleteInBatches(ctx, workspaceID, "learning_candidates", `DELETE FROM learning_candidates c WHERE c.ctid IN (
		SELECT c.ctid FROM learning_candidates c WHERE c.workspace_id=$1
		AND c.updated_at < now() - make_interval(days => $2)
		AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id))
		AND NOT EXISTS (SELECT 1 FROM learning_candidates n WHERE (n.workspace_id,n.prior_candidate_id)=(c.workspace_id,c.id))
		LIMIT $3)`, opts, workspaceID, days)
	return db.auditRetention(ctx, workspaceID, n, err, "retain-learning", "learning_candidates",
		map[string]any{"candidates": n}) // n is a row count from this pass
}

// Export returns the gap report metadata of one workspace. Snapshot bodies are
// omitted. The query filters by workspace explicitly as well as through
// row-level security. The payload is rejected if a secret pattern is still
// present.
func (db *DB) Export(ctx context.Context, workspaceID string) ([]byte, error) {
	var payload []byte
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, state, category, summary FROM gap_reports WHERE workspace_id=$1 ORDER BY created_at, id
		`, workspaceID)
		if err != nil {
			return fmt.Errorf("query gap reports: %w", err)
		}
		defer rows.Close()
		var gaps []map[string]string
		for rows.Next() {
			var id, state, category, summary string
			if err := rows.Scan(&id, &state, &category, &summary); err != nil {
				return fmt.Errorf("scan gap report: %w", err)
			}
			gaps = append(gaps, map[string]string{"id": id, "state": state, "category": category, "summary": summary})
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read gap reports: %w", err)
		}
		raw, err := json.Marshal(map[string]any{"gaps": gaps})
		if err != nil {
			return fmt.Errorf("encode export: %w", err)
		}
		if policy.HasSecret(string(raw)) {
			return errors.New("export contained a secret and was refused")
		}
		payload = raw
		return nil
	})
	return payload, err
}
