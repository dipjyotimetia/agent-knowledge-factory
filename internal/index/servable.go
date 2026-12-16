package index

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// This file is the one definition of what may be served. Each mechanism that
// stops knowledge from being served keeps its own trigger and authority
// (operator hold, quarantine, withdrawal, source revocation, lifecycle window,
// data-access expiry); only the read-time question is answered here, so that
// every reader asks it the same way (ADR 0023).
//
// A publication hold is not part of it. A hold freezes the published pointer;
// it does not stop the release that pointer names from being served.

// releaseServableSQL is true while the workspace's published release may be
// read: retrieval is enabled and no open quarantine covers it. w is the
// workspaces row. readScopeSQL and requireAvailable both use it.
const releaseServableSQL = `NOT w.retrieval_unavailable
				AND NOT EXISTS (SELECT 1 FROM release_quarantines q WHERE q.workspace_id=w.id AND q.cleared_at IS NULL
					AND (q.git_sha=w.published_sha OR q.release_id=w.active_release_id))`

// itemWithdrawnSQL is true when an item, ki, of the release in scope has been
// taken out of circulation, as opposed to having merely aged: a source it
// cites is not shareable now (source connectors), an operator withdrew it, or its scope is
// narrower than the workspace (knowledge lifecycle). $2 is the read kind; only a private
// candidate read relaxes the withdrawal to the unchanged text, so that a
// remediation can be evaluated before it is promoted.
const itemWithdrawnSQL = `(EXISTS (
			    SELECT 1 FROM knowledge_source_links l
			    WHERE l.workspace_id = ki.workspace_id AND l.release_id = scope.release_id AND l.knowledge_uri = ki.uri
			      AND NOT (l.link_state = 'active' AND source_access_allowed(l.workspace_id, l.source_id, l.location)))
			  OR knowledge_withdrawn(ki.workspace_id, ki.uri, ki.title, ki.description, ki.body, $2::text <> 'candidate')
			  OR coalesce(ki.metadata->'lifecycle'->>'scope', 'workspace') <> 'workspace')`

// itemServedSQL is the read-time check on one item, ki, of the release in
// scope: it is not withdrawn, a structured contract is inside its window and
// its lifecycle interval allows it now. now is the parameter number of the
// caller's clock. The approval, stability and supersession columns are
// checked beside it by each statement, because the search reads them from the
// search index row.
func itemServedSQL(now int) string {
	return `
			  AND NOT ` + itemWithdrawnSQL + dataAccessServedSQL + lifecycleServedSQL(now)
}

// WithdrawnPaths lists the paths of a release's items that are withdrawn in
// the sense of itemWithdrawnSQL. The curator never reads them, so withdrawn
// text cannot reach a model through the pinned tree. An item that is merely
// expired or stale is not listed: correcting it is the curator's work. An item
// whose check cannot be decided is listed.
func WithdrawnPaths(ctx context.Context, tx pgx.Tx, workspace, releaseID string) ([]string, error) {
	if releaseID == "" {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		WITH scope AS (
			SELECT r.id AS release_id, r.git_sha AS sha FROM knowledge_releases r
			WHERE r.workspace_id=$1 AND r.id=$3::uuid
		)
		SELECT DISTINCT ki.path FROM knowledge_items ki
		JOIN scope ON scope.sha = ki.git_sha
		WHERE ki.workspace_id = $1
		  AND coalesce(`+itemWithdrawnSQL+`, true)
		ORDER BY ki.path`, workspace, "published", releaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out = append(out, path)
	}
	return out, rows.Err()
}

// ServedItem is one published item as a server-side reader sees it.
type ServedItem struct {
	URI, Path, Title, Description, Body string
	ItemType, ConceptType, Digest       string
	Metadata                            []byte
}

// ServedItems returns up to limit approved, current items of a release that a
// published read of it would serve at now, ordered by URI, with their content
// digest. It is the reader for server-side work that must see exactly what
// agents see, such as the claim and conflict scan. It reads the release named,
// whatever the published pointer says.
func ServedItems(ctx context.Context, tx pgx.Tx, workspace, releaseID string, now time.Time, limit int) ([]ServedItem, error) {
	rows, err := tx.Query(ctx, `
		WITH scope AS (
			SELECT r.id AS release_id, r.git_sha AS sha FROM knowledge_releases r
			WHERE r.workspace_id=$1 AND r.id=$3::uuid
		)
		SELECT ki.uri, ki.path, ki.title, ki.description, ki.body, ki.item_type, ki.concept_type, ki.metadata,
		       knowledge_content_digest(ki.title, ki.description, ki.body)
		FROM knowledge_items ki
		JOIN scope ON scope.sha = ki.git_sha
		WHERE ki.workspace_id = $1
		  AND ki.approved AND ki.status = 'stable' AND coalesce(ki.superseded_by, '') = ''`+itemServedSQL(4)+`
		ORDER BY ki.uri
		LIMIT $5`, workspace, "published", releaseID, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ServedItem
	for rows.Next() {
		var it ServedItem
		if err := rows.Scan(&it.URI, &it.Path, &it.Title, &it.Description, &it.Body, &it.ItemType, &it.ConceptType, &it.Metadata, &it.Digest); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ServedItemText returns the title, description, aliases and body of one item
// of a release, joined by newlines, when a published read of the release
// would serve it at now and its body is at most maxBody bytes. ok is false
// otherwise. It is for in-process comparison, such as the drift relevance
// check; an item that is withdrawn or out of its window is never returned.
func ServedItemText(ctx context.Context, tx pgx.Tx, workspace, releaseID, uri string, now time.Time, maxBody int) (string, bool, error) {
	if releaseID == "" {
		return "", false, nil
	}
	var text string
	err := tx.QueryRow(ctx, `
		WITH scope AS (
			SELECT r.id AS release_id, r.git_sha AS sha FROM knowledge_releases r
			WHERE r.workspace_id=$1 AND r.id=$3::uuid
		)
		SELECT ki.title || E'\n' || ki.description || E'\n' || coalesce(ki.metadata->>'aliases', '') || E'\n' || ki.body
		FROM knowledge_items ki
		JOIN scope ON scope.sha = ki.git_sha
		WHERE ki.workspace_id = $1 AND ki.uri = $5 AND octet_length(ki.body) <= $6
		  AND ki.approved AND ki.status = 'stable' AND coalesce(ki.superseded_by, '') = ''`+itemServedSQL(4)+`
		LIMIT 1`, workspace, "published", releaseID, now, uri, maxBody).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return text, true, nil
}

// PublishedReadable returns the published revision and up to limit of its
// approved, current items of one type that the curator may read, ordered by
// URI, with the body cut to bodyBytes. It applies the same release check as
// search and get, and the same withdrawal check as WithdrawnPaths: nothing of
// a quarantined or disabled release is returned, nor a withdrawn item or one
// whose source was revoked. The revision is empty when nothing is published or
// the release may not be read.
func PublishedReadable(ctx context.Context, tx pgx.Tx, workspace, itemType string, limit, bodyBytes int) (string, []ServedItem, error) {
	scope := readScope{workspace: workspace, kind: "published"}
	rows, err := tx.Query(ctx, readScopeSQL+`
		SELECT scope.sha, ki.uri, ki.path, ki.title, ki.description, left(ki.body, $9), ki.metadata
		FROM knowledge_items ki
		JOIN scope ON scope.sha = ki.git_sha
		WHERE ki.workspace_id = $1
		  AND ki.approved = true
		  AND ki.status = 'stable'
		  AND coalesce(ki.superseded_by, '') = ''
		  AND ki.item_type = $7
		  AND NOT coalesce(`+itemWithdrawnSQL+`, true)
		ORDER BY ki.uri
		LIMIT $8`, append(scope.args(), itemType, limit, bodyBytes)...)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var sha string
	var out []ServedItem
	for rows.Next() {
		var it ServedItem
		if err := rows.Scan(&sha, &it.URI, &it.Path, &it.Title, &it.Description, &it.Body, &it.Metadata); err != nil {
			return "", nil, err
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if sha == "" {
		var published string
		err := tx.QueryRow(ctx, readScopeSQL+`SELECT coalesce(scope.sha, '') FROM scope`, scope.args()...).Scan(&published)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", nil, err
		}
		sha = published
	}
	return sha, out, nil
}
