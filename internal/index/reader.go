package index

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PublishedReader is the retrieval capability for agent-facing surfaces.
type PublishedReader struct{ service *Service }

// Published returns the reader for the workspace's active release.
func (s *Service) Published() PublishedReader { return PublishedReader{service: s} }

// Search runs an item-level search against the active release.
func (r PublishedReader) Search(ctx context.Context, workspace, query, itemType string, limit int) ([]Hit, error) {
	return r.SearchRevision(ctx, workspace, query, itemType, limit, "")
}

// SearchRevision runs an item-level search against the active release. A
// non-empty revision names the release the caller expects.
func (r PublishedReader) SearchRevision(ctx context.Context, workspace, query, itemType string, limit int, revision string) ([]Hit, error) {
	hits, _, err := r.service.queryHits(ctx, readScope{workspace: workspace, kind: "published", revision: revision, fixture: r.service.fixture}, query, Filter{Type: itemType}, limit, true)
	return hits, err
}

// SearchFiltered is the item-level search with the release it was answered
// from and the section retrieval filters. A non-empty session pins the read to the release
// that issued it and fails with ErrRevisionChanged once the active release
// moves.
func (r PublishedReader) SearchFiltered(ctx context.Context, workspace, query string, filter Filter, limit int, session string) ([]Hit, ReleaseInfo, error) {
	return r.service.queryHits(ctx, readScope{workspace: workspace, kind: "published", session: session, fixture: r.service.fixture}, query, filter, limit, true)
}

// Get returns one published item and records the read in query_logs. A
// read that cannot be recorded fails.
func (r PublishedReader) Get(ctx context.Context, workspace, uri, revision string) (Item, error) {
	item, err := r.service.get(ctx, readScope{workspace: workspace, kind: "published", revision: revision, fixture: r.service.fixture}, uri)
	if err != nil {
		return Item{}, err
	}
	if err := r.service.logQuery(ctx, workspace, ReadLog{Operation: "get", Count: 1, URIs: []string{item.URI}}); err != nil {
		return Item{}, err
	}
	return item, nil
}

// Search and Get on an index service also enforce the published boundary.
func (s *Service) Search(ctx context.Context, workspace, query, itemType string, limit int) ([]Hit, error) {
	return s.Published().Search(ctx, workspace, query, itemType, limit)
}

// Get returns one published item. See PublishedReader.Get.
func (s *Service) Get(ctx context.Context, workspace, uri, revision string) (Item, error) {
	return s.Published().Get(ctx, workspace, uri, revision)
}

// EvaluationReader is bound to one private candidate or one pinned release.
// The caller cannot supply a workspace, candidate, or revision when reading.
type EvaluationReader struct {
	service *Service
	scope   readScope
}

// Search runs an item-level search against the bound candidate or release.
func (r EvaluationReader) Search(ctx context.Context, query string, limit int) ([]Hit, error) {
	hits, _, err := r.service.queryHits(ctx, r.scope, query, Filter{}, limit, false)
	return hits, err
}

// SearchFiltered is the item-level search with its release and the section retrieval filters.
func (r EvaluationReader) SearchFiltered(ctx context.Context, query string, filter Filter, limit int) ([]Hit, ReleaseInfo, error) {
	return r.service.queryHits(ctx, r.scope, query, filter, limit, false)
}

// Get returns one item from the bound candidate or release.
func (r EvaluationReader) Get(ctx context.Context, uri string) (Item, error) {
	return r.service.get(ctx, r.scope, uri)
}

// BaselineForEvaluation pins both the immutable release ID and its SHA.
func (s *Service) BaselineForEvaluation(workspace, releaseID, sha string) EvaluationReader {
	return EvaluationReader{service: s, scope: readScope{workspace: workspace, kind: "baseline", revision: sha, id: releaseID}}
}

// CandidateForEvaluation binds a reader to one already staged private
// candidate, for the evaluation that owns it (execution replay). It is a trusted
// constructor like BaselineForEvaluation: no HTTP route, MCP tool or public
// reader can call it, and the read it returns still goes through the scope
// statement, which resolves only an unexpired candidate of the workspace named
// here and the operation that staged it.
func (s *Service) CandidateForEvaluation(workspace, id, operation string) EvaluationReader {
	return EvaluationReader{service: s, scope: readScope{workspace: workspace, kind: "candidate", id: id, operation: operation}}
}

type readScope struct {
	workspace, kind, revision, id, operation string
	// session pins a published read to the release that issued it (section retrieval).
	session string
	fixture bool
}

func (s readScope) args() []any {
	return []any{s.workspace, s.kind, s.revision, s.id, s.operation, s.fixture}
}

// Keep the pointer and release check in the statement that reads the items.
const readScopeSQL = `
	WITH scope AS (
		SELECT CASE $2::text
			WHEN 'published' THEN CASE WHEN w.published_sha <> ''
				AND w.published_sha NOT LIKE 'candidate:%'
				AND ($3::text = '' OR $3 = w.published_sha)
				AND ` + releaseServableSQL + `
				AND ($6::boolean OR EXISTS (
					SELECT 1 FROM knowledge_releases r WHERE (r.workspace_id,r.id,r.git_sha)=(w.id,w.active_release_id,w.published_sha)
				)) THEN w.published_sha END
			WHEN 'baseline' THEN (
				SELECT r.git_sha FROM knowledge_releases r
				WHERE r.workspace_id=w.id AND r.id::text=$4 AND r.git_sha=$3
			)
			WHEN 'candidate' THEN (
				SELECT 'candidate:'||c.id::text FROM publication_candidates c
				WHERE c.workspace_id=w.id AND c.id::text=$4
				  AND c.operation_id::text IS NOT DISTINCT FROM NULLIF($5::text,'')
				  AND c.expires_at>clock_timestamp()
			)
			WHEN 'fixture' THEN CASE WHEN $6 THEN $3 END
		END AS sha,
		CASE $2::text
			WHEN 'published' THEN w.active_release_id
			WHEN 'baseline' THEN (SELECT r.id FROM knowledge_releases r WHERE r.workspace_id=w.id AND r.id::text=$4 AND r.git_sha=$3)
		END AS release_id
		FROM workspaces w WHERE w.id=$1
	)
`

func candidateRevision(id string) (string, error) {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id {
		return "", ErrNotFound
	}
	return "candidate:" + id, nil
}

// StageCandidate creates the private corpus once and returns its evaluation capability.
func (s *Service) StageCandidate(ctx context.Context, workspace, id, operation, root string) (EvaluationReader, error) {
	key, err := candidateRevision(id)
	if err != nil {
		return EvaluationReader{}, err
	}
	docs, err := s.loadDocs(root)
	if err != nil {
		return EvaluationReader{}, err
	}
	scope := readScope{workspace: workspace, kind: "candidate", id: id, operation: operation}
	err = s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		// Staging serializes on the candidate, not on the workspace pointer
		// row. A bulk insert can take minutes, and a lock on the pointer row
		// for that long made every search wait (ADR 0018). Promotion, switch
		// and rollback still lock the pointer row and read the hold and the
		// generation when they move it; they only rename rows that a finished
		// staging committed. Two stagings of the same candidate, and a drop of
		// it, take the same transaction lock, so the "not yet staged" check
		// below cannot race.
		if err := lockStage(ctx, tx, workspace, key); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workspaces WHERE id=$1)`, workspace).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		var staged *string
		if err := tx.QueryRow(ctx, readScopeSQL+`SELECT sha FROM scope
			WHERE NOT EXISTS (SELECT 1 FROM knowledge_items k WHERE k.workspace_id=$1 AND k.git_sha=scope.sha)
			  AND NOT EXISTS (SELECT 1 FROM publication_receipts r WHERE r.workspace_id=$1 AND r.candidate_id::text=$4)`,
			scope.args()...).Scan(&staged); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if staged == nil || *staged != key {
			return ErrNotFound
		}
		if err := s.insertDocs(ctx, tx, workspace, key, docs); err != nil {
			return err
		}
		if s.hooks.beforeStageCommit != nil {
			s.hooks.beforeStageCommit()
		}
		return nil
	})
	if err != nil {
		return EvaluationReader{}, err
	}
	return EvaluationReader{service: s, scope: scope}, nil
}

// DropCandidate removes a staged private candidate index. An ID that is not a
// canonical UUID returns ErrNotFound.
func (s *Service) DropCandidate(ctx context.Context, workspace, id string) error {
	key, err := candidateRevision(id)
	if err != nil {
		return err
	}
	return s.dropStage(ctx, workspace, key)
}

// FixtureForEvaluation binds a reader to one fixture revision for tests and
// evaluation tooling.
func (s *Service) FixtureForEvaluation(workspace, revision string) EvaluationReader {
	return EvaluationReader{service: s, scope: readScope{workspace: workspace, kind: "fixture", revision: revision,
		fixture: s.fixture && !strings.HasPrefix(revision, "candidate:")}}
}

// lockStage takes the transaction lock that serializes writers of one staged
// revision of one workspace: candidate staging and dropping a stage. It does
// not touch the workspace row, so reads and pointer moves do not wait for it.
func lockStage(ctx context.Context, tx pgx.Tx, workspace, sha string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('akf.stage:' || $1 || ':' || $2, 0))`, workspace, sha)
	return err
}

// Servable reports whether the workspace has a release that search, context
// and get would serve now: a published pointer with its release row, not
// quarantined and not marked retrieval-unavailable. It is the same predicate
// those reads use, so readiness and serving cannot disagree. A workspace that
// does not exist is not servable.
func (r PublishedReader) Servable(ctx context.Context, workspace string) (bool, error) {
	scope := readScope{workspace: workspace, kind: "published", fixture: r.service.fixture}
	var sha *string
	err := r.service.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, readScopeSQL+`SELECT sha FROM scope`, scope.args()...).Scan(&sha)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return sha != nil, nil
}
