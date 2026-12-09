package postgres

import (
	"context"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/jackc/pgx/v5"
)

// prunableReleasesSQL selects the releases whose staged index rows retention
// may delete. $1 is the workspace and $2 the number of most recently installed
// releases to keep. A release is kept (not prunable) when it is:
//   - active or last safe, or shares a commit with a kept release (index rows
//     are keyed by commit, not by release);
//   - one of the $2 most recently installed releases (rollback targets);
//   - named by an open quarantine (the operator may inspect or clear it);
//   - the base of an investigation attempt that is still in flight;
//   - the baseline of an execution comparison from the last seven days.
//
// The release row, its receipt and every control event naming it are never
// deleted. Only commits that look like a Git SHA are considered, so private
// candidates are left to deleteCandidates.
const prunableReleasesSQL = `
	WITH w AS (
		SELECT published_sha, active_release_id, last_safe_release_id FROM workspaces WHERE id=$1
	), keep AS (
		SELECT active_release_id AS id FROM w
		UNION SELECT last_safe_release_id FROM w
		UNION (SELECT id FROM knowledge_releases WHERE workspace_id=$1 ORDER BY installed_at DESC, id LIMIT $2)
		UNION SELECT release_id FROM release_quarantines WHERE workspace_id=$1 AND cleared_at IS NULL
		UNION SELECT base_release_id FROM investigation_attempts WHERE workspace_id=$1 AND state IN ('queued','running','review','parked')
		UNION SELECT baseline_release_id FROM execution_comparisons WHERE workspace_id=$1 AND created_at > now() - interval '7 days'
	), keep_sha AS (
		SELECT r.git_sha FROM knowledge_releases r JOIN keep k ON k.id=r.id WHERE r.workspace_id=$1
		UNION SELECT published_sha FROM w
	), prunable AS (
		SELECT r.id, r.git_sha FROM knowledge_releases r
		WHERE r.workspace_id=$1 AND r.pruned_at IS NULL AND r.git_sha ~ '^[a-f0-9]{40}$'
		  AND NOT EXISTS (SELECT 1 FROM keep k WHERE k.id=r.id)
		  AND NOT EXISTS (SELECT 1 FROM keep_sha s WHERE s.git_sha=r.git_sha)
	)`

// pruneReleases deletes the index rows (items, and by cascade their search
// rows and sections) of superseded releases outside the retained set, then
// marks those releases pruned and drops their source links. Each batch takes
// the workspace row lock that promotion and rollback also take, so a release
// that a concurrent switch is making active is never pruned underneath it,
// and re-checks both holds under that lock. A legal hold stops the pass with
// errHeld; a publication hold stops pruning only. Counts are merged only after
// a batch commits, and what committed batches removed is audited even when a
// later batch fails.
func (db *DB) pruneReleases(ctx context.Context, workspaceID string, keep int, opts RetentionOptions) error {
	var items, releases, links int64
	err := db.pruneReleaseBatches(ctx, workspaceID, keep, opts, &items, &releases, &links)
	if links > 0 {
		telemetry.RetentionRowsDeleted.Add(uint64(links), "knowledge_source_links")
	}
	return db.auditRetention(ctx, workspaceID, items+releases, err, "retain-releases", "knowledge_releases",
		map[string]any{"releases_pruned": releases, "items_deleted": items, "source_links_deleted": links, "keep": keep})
}

func (db *DB) pruneReleaseBatches(ctx context.Context, workspaceID string, keep int, opts RetentionOptions, items, releases, links *int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var n, batchReleases, batchLinks int64
		stop := false
		err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
			// Reset: a retried closure must not carry counts of a rolled-back try.
			n, batchReleases, batchLinks, stop = 0, 0, 0, false
			var legal, held bool
			if err := tx.QueryRow(ctx, `SELECT legal_hold, publication_hold FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspaceID).Scan(&legal, &held); err != nil {
				return fmt.Errorf("read workspace holds: %w", err)
			}
			if legal {
				return errHeld
			}
			if held {
				stop = true
				return nil
			}
			tag, err := tx.Exec(ctx, prunableReleasesSQL+`
				DELETE FROM knowledge_items k WHERE k.ctid IN (
					SELECT k.ctid FROM knowledge_items k WHERE k.workspace_id=$1 AND k.git_sha IN (SELECT git_sha FROM prunable) LIMIT $3)`,
				workspaceID, keep, opts.BatchSize)
			if err != nil {
				return fmt.Errorf("prune release items: %w", err)
			}
			n = tag.RowsAffected()
			if n >= int64(opts.BatchSize) {
				return nil
			}
			// The last batch: every prunable commit has no rows left.
			if tag, err = tx.Exec(ctx, prunableReleasesSQL+`
				DELETE FROM knowledge_source_links l WHERE l.workspace_id=$1 AND l.release_id IN (SELECT id FROM prunable)
				AND $3::int > 0`, workspaceID, keep, opts.BatchSize); err != nil {
				return fmt.Errorf("prune release source links: %w", err)
			}
			batchLinks = tag.RowsAffected()
			if tag, err = tx.Exec(ctx, prunableReleasesSQL+`
				UPDATE knowledge_releases r SET pruned_at=clock_timestamp() WHERE r.workspace_id=$1 AND r.id IN (SELECT id FROM prunable)
				AND NOT EXISTS (SELECT 1 FROM knowledge_items k WHERE k.workspace_id=r.workspace_id AND k.git_sha=r.git_sha)
				AND $3::int > 0`, workspaceID, keep, opts.BatchSize); err != nil {
				return fmt.Errorf("mark releases pruned: %w", err)
			}
			batchReleases = tag.RowsAffected()
			return nil
		})
		if err != nil {
			return err
		}
		*items += n
		*releases += batchReleases
		*links += batchLinks
		if n > 0 {
			telemetry.RetentionRowsDeleted.Add(uint64(n), "knowledge_items")
		}
		db.beat(opts)
		if stop || n < int64(opts.BatchSize) {
			return nil
		}
	}
}

// purgeEmbeddings deletes embedding cache rows (both the real[] cache and the
// pgvector store) that are no longer needed:
//   - a row whose content digest no section in the database references, so
//     its text left every retained release and every live candidate. A grace
//     hour avoids racing an embedding that is being stored for a section
//     staged moments ago;
//   - a row whose digest is referenced only by withdrawn items or by items
//     whose source link is revoked or no longer shareable. The re-embed
//     workflow does not recompute those, because it embeds served sections only.
func (db *DB) purgeEmbeddings(ctx context.Context, workspaceID string, opts RetentionOptions) error {
	var total int64
	err := func() error {
		for _, table := range []string{"knowledge_embeddings", "knowledge_ann_embeddings"} {
			n, err := db.deleteInBatches(ctx, workspaceID, table, `DELETE FROM `+table+` e WHERE e.ctid IN (
				SELECT e.ctid FROM `+table+` e WHERE e.workspace_id=$1 AND e.created_at < now() - interval '1 hour'
				AND NOT EXISTS (SELECT 1 FROM knowledge_sections s WHERE s.workspace_id=e.workspace_id AND s.body_digest=e.content_digest)
				LIMIT $2)`, opts, workspaceID)
			total += n
			if err != nil {
				return err
			}
			n, err = db.deleteInBatches(ctx, workspaceID, table, `DELETE FROM `+table+` e WHERE e.ctid IN (
				SELECT e.ctid FROM `+table+` e WHERE e.workspace_id=$1
				AND EXISTS (`+unservedSectionSQL+`)
				AND NOT EXISTS (`+servedSectionSQL+`)
				LIMIT $2)`, opts, workspaceID)
			total += n
			if err != nil {
				return err
			}
		}
		return nil
	}()
	return db.auditRetention(ctx, workspaceID, total, err, "retain-embeddings", "knowledge_embeddings",
		map[string]any{"embeddings_deleted": total})
}

// unservedSectionSQL matches a section with the digest of embedding row e
// whose item is withdrawn, or is linked to a source that is revoked or no
// longer shareable in any release.
const unservedSectionSQL = `SELECT 1 FROM knowledge_sections s JOIN knowledge_items ki ON (ki.workspace_id, ki.id)=(s.workspace_id, s.knowledge_item_id)
	WHERE s.workspace_id=e.workspace_id AND s.body_digest=e.content_digest
	AND (knowledge_withdrawn(ki.workspace_id, ki.uri, ki.title, ki.description, ki.body, true)
		OR EXISTS (SELECT 1 FROM knowledge_source_links l WHERE l.workspace_id=ki.workspace_id AND l.knowledge_uri=ki.uri
			AND NOT (l.link_state='active' AND source_access_allowed(l.workspace_id, l.source_id, l.location))))`

// servedSectionSQL matches a section with the same digest in an item of the
// active release that is still served: not withdrawn and with no revoked link.
const servedSectionSQL = `SELECT 1 FROM knowledge_sections s JOIN knowledge_items ki ON (ki.workspace_id, ki.id)=(s.workspace_id, s.knowledge_item_id)
	JOIN workspaces w ON w.id=ki.workspace_id AND ki.git_sha=w.published_sha
	WHERE s.workspace_id=e.workspace_id AND s.body_digest=e.content_digest
	AND NOT knowledge_withdrawn(ki.workspace_id, ki.uri, ki.title, ki.description, ki.body, true)
	AND NOT EXISTS (SELECT 1 FROM knowledge_source_links l WHERE l.workspace_id=ki.workspace_id AND l.release_id=w.active_release_id AND l.knowledge_uri=ki.uri
		AND NOT (l.link_state='active' AND source_access_allowed(l.workspace_id, l.source_id, l.location)))`
