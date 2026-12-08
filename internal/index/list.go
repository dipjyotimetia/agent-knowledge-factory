package index

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Bounds of a list page. MaxListLimit equals maxLoggedURIs, so every item of
// a page is attributed in query_logs.item_uris.
const (
	DefaultListLimit = 50
	MaxListLimit     = maxLoggedURIs
	maxListCursor    = 512
)

// ErrInvalidList means a list filter, cursor or limit is out of range.
var ErrInvalidList = errors.New("invalid list request")

// ListPage is one page of item metadata in URI order. NextCursor is the URI
// to pass as after for the next page, empty on the last page.
type ListPage struct {
	Items      []Hit
	Release    ReleaseInfo
	NextCursor string
}

// List returns metadata of the approved items of the active release in URI
// order, after the given URI. It reads through the same visibility statement
// as Get and search: approved and stable, not superseded, the pinned active
// release, the data-access review window, source revocation, lifecycle and
// withdrawal, with the caller's authz tags applied by row-level security. A
// quarantined release or disabled retrieval is ErrUnavailable. Bodies are not
// returned: Snippet is empty.
func (r PublishedReader) List(ctx context.Context, workspace, itemType, after string, limit int) (ListPage, error) {
	if limit == 0 {
		limit = DefaultListLimit
	}
	if limit < 1 || limit > MaxListLimit || !validListCursor(after) {
		return ListPage{}, ErrInvalidList
	}
	switch itemType {
	case "", "concept", "skill", "data-access":
	default:
		return ListPage{}, ErrInvalidList
	}
	s := r.service
	scope := readScope{workspace: workspace, kind: "published", fixture: s.fixture}
	page := ListPage{Items: []Hit{}}
	err := s.DB.WithWorkspaceRead(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		info, ok, err := s.enter(ctx, tx, scope)
		if err != nil {
			return err
		}
		page.Release = info
		if !ok {
			return nil
		}
		rows, err := tx.Query(ctx, readScopeSQL+`
			SELECT ki.uri, ki.title, ki.description, ki.git_sha, ki.path,
			       ki.item_type, ki.trust_tier, ki.stale, ki.warnings, ki.metadata, ki.last_reviewed_at
			FROM knowledge_items ki
			JOIN scope ON scope.sha = ki.git_sha
			WHERE ki.workspace_id = $1
			  AND ki.approved = true
			  AND ki.status = 'stable'
			  AND ($2 <> 'published' OR coalesce(ki.superseded_by, '') = '')`+sourceWithdrawnSQL+dataAccessServedSQL+lifecycleServedSQL(7)+`
			  AND ($8 = '' OR ki.item_type = $8)
			  AND ki.uri > $9
			ORDER BY ki.uri
			LIMIT $10
		`, append(scope.args(), s.now(), itemType, after, limit+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		scanned := 0
		for rows.Next() {
			scanned++
			var hit Hit
			var warnings, meta []byte
			var reviewed *time.Time
			if err := rows.Scan(&hit.URI, &hit.Title, &hit.Description, &hit.Revision, &hit.Path,
				&hit.ItemType, &hit.TrustTier, &hit.Stale, &warnings, &meta, &reviewed); err != nil {
				return err
			}
			if scanned > limit {
				// One row past the page: there is a next page, and it starts
				// after the last row of this one.
				page.NextCursor = after
				break
			}
			after = hit.URI
			if hit.Revision != info.SHA {
				return ErrRevisionChanged
			}
			if reviewed != nil {
				hit.LastReviewed = reviewed.UTC().Format(time.RFC3339)
			}
			if err := json.Unmarshal(warnings, &hit.Warnings); err != nil {
				return err
			}
			hit.Sources = sourceRefs(meta)
			if hit.Stale {
				hit.Warnings = appendUnique(hit.Warnings, "stale")
			}
			if !attachContract(&hit, meta, s.now()) || !attachLifecycle(&hit, meta, s.now()) {
				continue
			}
			page.Items = append(page.Items, hit)
		}
		return rows.Err()
	})
	if err != nil {
		return ListPage{}, err
	}
	// The read is attributed as a list, apart from searches so it does not
	// count as a retrieval. The query is a fixed marker, never caller text.
	if err := s.logQuery(ctx, workspace, ReadLog{Operation: "list", Query: "[list]", Count: len(page.Items), URIs: hitURIs(page.Items)}); err != nil {
		return ListPage{}, err
	}
	return page, nil
}

// validListCursor accepts an empty cursor or one shaped like an item URI: the
// cursor is the last URI of the previous page. It applies the character rules
// of mcpserver.ValidKnowledgeURI (which this package cannot import), so a NUL,
// a control character or invalid UTF-8 is refused here and never reaches the
// database.
func validListCursor(after string) bool {
	if after == "" {
		return true
	}
	rest, ok := strings.CutPrefix(after, "kb://")
	if !ok || len(after) > maxListCursor || !utf8.ValidString(after) {
		return false
	}
	authority, path, found := strings.Cut(rest, "/")
	if !found || authority == "" || path == "" {
		return false
	}
	for _, r := range rest {
		if r < 0x21 || r == 0x7f || r == '\\' || r == '%' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}
