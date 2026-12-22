// Package index builds the rebuildable Postgres full-text index from a Git tree
// of OKF concepts and Agent Skills. Search never returns a SHA that is not the
// workspace's published revision, and it never returns draft, deprecated, or
// superseded documents.
package index

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrInvalidQuery means the caller sent an empty or oversized search.
var ErrInvalidQuery = errors.New("invalid search query")

// ErrNotFound means the URI is not in the published revision.
var ErrNotFound = errors.New("knowledge item not found")

// ErrUnavailable means retrieval is disabled for the workspace. This happens
// after a quarantine of the active release with no safe release to serve. It
// is distinct from an empty result so a caller cannot mistake it for "no knowledge".
var ErrUnavailable = errors.New("retrieval is unavailable")

// Service indexes one workspace at a time.
type Service struct {
	DB  *postgres.DB
	Now func() time.Time
	// DataAccess is the workspace's data-access policy (data-access contracts). The zero value
	// is the default policy.
	DataAccess dataaccess.Policy
	// Lifecycle is the workspace's lifecycle and authority policy (knowledge lifecycle). The
	// zero value is the unconfigured policy.
	Lifecycle lifecycle.Policy
	// SectionBytes bounds one indexed section's text (section retrieval). Zero is the
	// default. It applies to items indexed after it is set.
	SectionBytes int
	// TextSearchConfig is the PostgreSQL text-search configuration of the
	// workspace (retrieval.text_search_config). Empty is "english". Stored
	// vectors are built with it at index time and queries are parsed with it,
	// so a change needs a reindex: the next publication rebuilds the active
	// release with the new configuration (docs/runbooks/retrieval.md).
	TextSearchConfig string
	fixture          bool
	// counts caches vector-read section counts (warnings only). Nil disables it.
	counts *countCache
	hooks  serviceHooks
}

// serviceHooks are test seams. They are nil outside tests.
type serviceHooks struct {
	// afterEnter runs inside a section read, after its release check.
	afterEnter func()
	// beforeStageCommit runs inside candidate staging, after the bulk insert.
	beforeStageCommit func()
}

// New returns a search service.
func New(db *postgres.DB) *Service {
	return &Service{DB: db, Now: time.Now, counts: newCountCache()}
}

// NewFixture permits direct pointer writes for isolated local fixtures. Those
// writes skip the publication hold and generation checks, so it asks for the
// running test: production moves the pointer only through
// internal/publication. The dead-code check in CI fails if a binary reaches
// it. t is a testing.TB, named by its methods so that no binary links the
// testing package.
func NewFixture(t interface {
	Helper()
	Cleanup(func())
}, db *postgres.DB) *Service {
	t.Helper()
	svc := New(db)
	svc.fixture = true
	return svc
}

// ErrInvalidBundle means a knowledge tree could not be built into an index.
var ErrInvalidBundle = errors.New("invalid knowledge bundle")

var errDirectPublication = errors.New("direct index publication is disabled")

// Document is one indexed item.
type Document struct {
	URI         string
	ItemType    string
	ConceptType string
	Title       string
	Description string
	Body        string
	Path        string
	Status      string
	TrustTier   string
	Approved    bool
	Superseded  string
	Stale       bool
	Warnings    []string
	Headings    string
	// Aliases are the item's other names (okf.Concept.Aliases). They are
	// indexed with the title's weight and stored in metadata.aliases.
	Aliases  []string
	Metadata map[string]any
	// LastReviewed is the newest human verification. Nil when none is recorded;
	// it is never the indexing time.
	LastReviewed *time.Time
	// Edges are the item's knowledge edges (ADR 0024), derived from the same
	// tree by internal/knowledge/graph and written with the item.
	Edges []graph.Edge
}

// Hit is a search result. Snippet is a short extract, not the whole document.
type Hit struct {
	URI          string   `json:"uri"`
	Title        string   `json:"title"`
	Snippet      string   `json:"snippet"`
	Revision     string   `json:"revision"`
	Path         string   `json:"path"`
	ItemType     string   `json:"type"`
	TrustTier    string   `json:"trust_tier"`
	Stale        bool     `json:"stale"`
	Warnings     []string `json:"warnings"`
	Sources      []string `json:"sources"`
	Description  string   `json:"description"`
	LastReviewed string   `json:"last_reviewed,omitempty"`
	// Rank is the 1-based position in the result list. It is an order, never a
	// confidence: the ranker's raw scores are not exposed (section retrieval).
	Rank int `json:"rank,omitempty"`
	// SectionID and HeadingPath name the matched section when the result came
	// from section retrieval. The section's text is the Snippet.
	SectionID   string `json:"section_id,omitempty"`
	HeadingPath string `json:"heading_path,omitempty"`
	// Lifecycle is the item's lifecycle metadata (knowledge lifecycle). It is absent for an
	// item that carries none. These are the author's statements and the
	// policy version they were checked under, never authority.
	Lifecycle *LifecycleView `json:"lifecycle,omitempty"`
	// DataAccess is the typed, validated contract of a data-access page
	// (data-access contracts). It is absent for every other item. It describes access: it holds no rows and
	// grants no permission.
	DataAccess *dataaccess.View `json:"data_access,omitempty"`
	// Aliases are the item's other names, used by the ranker for exact name
	// matches. They are not part of the result shape.
	Aliases []string `json:"-"`
}

// Item is a full published document.
type Item struct {
	Hit
	Body string `json:"body"`
}

// Reindex loads root, writes items for sha, and points the workspace at that SHA
// in the same transaction. The previous SHA's rows stay so a rollback can
// republish them.
func (s *Service) Reindex(ctx context.Context, workspaceID, sha, root string) error {
	if !s.fixture {
		return errDirectPublication
	}
	if strings.TrimSpace(sha) == "" || strings.HasPrefix(sha, "candidate:") {
		return errors.New("sha is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	now := s.now()
	bundle, err := okf.Load(abs, okf.Options{Now: now})
	if err != nil {
		return err
	}
	if !bundle.Conformant() {
		return errors.New("knowledge bundle is not conformant")
	}
	if err := s.checkContracts(bundle); err != nil {
		return err
	}
	loaded, err := skills.LoadTree(abs)
	if err != nil {
		return err
	}
	for _, skill := range loaded {
		if !skill.Valid() {
			return fmt.Errorf("skill %s is not valid", skill.Name)
		}
	}
	if err := s.checkLifecycle(bundle, loaded); err != nil {
		return err
	}
	docs := s.withEdges(bundle, loaded, documents(bundle, loaded, s.now(), s.policy(), s.Lifecycle))
	return s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return s.replaceSHA(ctx, tx, workspaceID, sha, docs)
	})
}

// Stage writes a local fixture revision without changing the published SHA.
func (s *Service) Stage(ctx context.Context, workspaceID, sha, root string) error {
	if !s.fixture || sha == "" || strings.HasPrefix(sha, "candidate:") {
		return errDirectPublication
	}
	docs, err := s.loadDocs(root)
	if err != nil {
		return err
	}
	return s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		var published string
		if err := tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspaceID).Scan(&published); err != nil {
			return err
		}
		if published == sha {
			return errDirectPublication
		}
		return s.insertDocs(ctx, tx, workspaceID, sha, docs)
	})
}

// Promote makes a staged revision the published SHA and marks the previous one superseded.
func (s *Service) Promote(ctx context.Context, workspaceID, sha string) error {
	if !s.fixture || sha == "" || strings.HasPrefix(sha, "candidate:") {
		return errDirectPublication
	}
	return s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		var previous string
		if err := tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id = $1 FOR NO KEY UPDATE`, workspaceID).Scan(&previous); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_items WHERE workspace_id = $1 AND git_sha = $2`, workspaceID, sha).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no staged revision %s", sha)
		}
		if previous != "" && previous != sha {
			if _, err := tx.Exec(ctx, `
				UPDATE knowledge_items SET superseded_by = $1
				WHERE workspace_id = $2 AND git_sha = $3 AND coalesce(superseded_by, '') = ''
			`, sha, workspaceID, previous); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE knowledge_search_index SET superseded_by = $1
				WHERE workspace_id = $2 AND git_sha = $3 AND coalesce(superseded_by, '') = ''
			`, sha, workspaceID, previous); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE workspaces SET published_sha = $1 WHERE id = $2`, sha, workspaceID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return postgres.ErrNotFound
		}
		return nil
	})
}

// DropStage deletes an inactive local fixture revision.
func (s *Service) DropStage(ctx context.Context, workspaceID, sha string) error {
	if !s.fixture || strings.HasPrefix(sha, "candidate:") {
		return errDirectPublication
	}
	return s.dropStage(ctx, workspaceID, sha)
}

func (s *Service) dropStage(ctx context.Context, workspaceID, sha string) error {
	return s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockStage(ctx, tx, workspaceID, sha); err != nil {
			return err
		}
		var published string
		if err := tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id = $1 FOR NO KEY UPDATE`, workspaceID).Scan(&published); err != nil {
			return err
		}
		if published == sha {
			return nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM knowledge_search_index WHERE workspace_id = $1 AND git_sha = $2`, workspaceID, sha); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM knowledge_items WHERE workspace_id = $1 AND git_sha = $2`, workspaceID, sha)
		return err
	})
}

func (s *Service) loadDocs(root string) ([]Document, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	now := s.now()
	bundle, err := okf.Load(abs, okf.Options{Now: now})
	if err != nil {
		return nil, err
	}
	if !bundle.Conformant() {
		return nil, fmt.Errorf("%w: OKF is not conformant", ErrInvalidBundle)
	}
	if err := s.checkContracts(bundle); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidBundle, err)
	}
	loaded, err := skills.LoadTree(abs)
	if err != nil {
		return nil, err
	}
	for _, skill := range loaded {
		if !skill.Valid() {
			return nil, fmt.Errorf("%w: skill %s", ErrInvalidBundle, skill.Name)
		}
	}
	if err := s.checkLifecycle(bundle, loaded); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidBundle, err)
	}
	return s.withEdges(bundle, loaded, documents(bundle, loaded, s.now(), s.policy(), s.Lifecycle)), nil
}

// withEdges attaches the knowledge edges of the tree to its documents. Edges
// over graph.MaxEdgesPerItem are dropped by the derivation and reported here
// as an index warning with their count, never their targets, and so are links
// whose fragment names no heading of the page they link to.
func (s *Service) withEdges(bundle *okf.Bundle, loaded []*skills.Skill, docs []Document) []Document {
	g := graph.Derive(bundle, loaded, graph.Options{SectionBytes: s.SectionBytes, Lifecycle: s.Lifecycle, DataAccess: s.policy()})
	for i := range docs {
		docs[i].Edges = g.Edges[docs[i].URI]
		if n := g.Dropped[docs[i].URI]; n > 0 {
			slog.Warn("index: knowledge edges over the per-item limit were dropped", "uri", docs[i].URI, "dropped", n, "limit", graph.MaxEdgesPerItem)
		}
		if n := g.Unresolved[docs[i].URI]; n > 0 {
			slog.Warn("index: link fragments name no heading of their target and read as links to the page", "uri", docs[i].URI, "links", n)
		}
	}
	return docs
}

func (s *Service) replaceSHA(ctx context.Context, tx pgx.Tx, workspaceID, sha string, docs []Document) error {
	if strings.TrimSpace(sha) == "" || strings.HasPrefix(sha, "candidate:") {
		return errDirectPublication
	}
	var previous string
	if err := tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id = $1 FOR NO KEY UPDATE`, workspaceID).Scan(&previous); err != nil {
		return err
	}
	if previous != "" && previous != sha {
		if _, err := tx.Exec(ctx, `
			UPDATE knowledge_items SET superseded_by = $1
			WHERE workspace_id = $2 AND git_sha = $3 AND coalesce(superseded_by, '') = ''
		`, sha, workspaceID, previous); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE knowledge_search_index SET superseded_by = $1
			WHERE workspace_id = $2 AND git_sha = $3 AND coalesce(superseded_by, '') = ''
		`, sha, workspaceID, previous); err != nil {
			return err
		}
	}
	if err := s.insertDocs(ctx, tx, workspaceID, sha, docs); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE workspaces SET published_sha = $1 WHERE id = $2`, sha, workspaceID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return postgres.ErrNotFound
	}
	return nil
}

func (s *Service) insertDocs(ctx context.Context, tx pgx.Tx, workspaceID, sha string, docs []Document) error {
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge_items WHERE git_sha = $1 AND workspace_id = $2`, sha, workspaceID); err != nil {
		return err
	}
	for _, doc := range docs {
		id := uuid.New()
		meta, err := json.Marshal(doc.Metadata)
		if err != nil {
			return err
		}
		warnings, err := json.Marshal(doc.Warnings)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
				INSERT INTO knowledge_items (
					id, workspace_id, uri, item_type, concept_type, title, description, body,
					git_sha, path, status, trust_tier, metadata, approved, superseded_by,
					stale, warnings, headings, last_reviewed_at
				) VALUES (
					$1, $2, $3, $4, $5, $6, $7, $8,
					$9, $10, $11, $12, $13, $14, NULLIF($15, ''),
					$16, $17, $18, $19
				)
			`, id, workspaceID, doc.URI, doc.ItemType, doc.ConceptType, doc.Title, doc.Description, doc.Body,
			sha, doc.Path, doc.Status, doc.TrustTier, meta, doc.Approved, doc.Superseded,
			doc.Stale, warnings, doc.Headings, doc.LastReviewed); err != nil {
			return fmt.Errorf("insert %s: %w", doc.URI, err)
		}
		if _, err := tx.Exec(ctx, `
				INSERT INTO knowledge_search_index (
					knowledge_item_id, workspace_id, document, approved, git_sha, status, superseded_by
				)
				SELECT id, workspace_id,
				       setweight(to_tsvector($2::regconfig, coalesce(title, '')), 'A')
				       || setweight(to_tsvector($2::regconfig, $3::text), 'A')
				       || setweight(to_tsvector($2::regconfig, coalesce(description, '')), 'B')
				       || setweight(to_tsvector($2::regconfig, coalesce(headings, '')), 'B')
				       || setweight(to_tsvector($2::regconfig, coalesce(body, '')), 'D'),
				       approved, git_sha, status, superseded_by
				FROM knowledge_items WHERE id = $1
			`, id, s.tsConfig(), aliasText(doc.Aliases)); err != nil {
			return fmt.Errorf("search index %s: %w", doc.URI, err)
		}
		if err := insertSections(ctx, tx, workspaceID, id, doc, s.SectionBytes, s.tsConfig()); err != nil {
			return fmt.Errorf("sections %s: %w", doc.URI, err)
		}
		if err := insertEdges(ctx, tx, workspaceID, id, doc.Edges); err != nil {
			return fmt.Errorf("edges %s: %w", doc.URI, err)
		}
	}
	return nil
}

// Filter narrows a search. Both fields are validated by the caller and matched
// as SQL parameters. An empty field is no filter.
type Filter struct {
	Type   string
	Domain string
}

// lexicalSearchSQL is the item search. Parameters: the read scope ($1-$6),
// item type ($7), query ($8), limit ($9), identifier patterns ($10), clock
// ($11) and domain ($12). Every candidate arm is restricted to the scope's
// revision, so the match operators read only the release being searched and
// not every retained release and staged candidate; the outer query applies the
// same revision and the visibility checks, so the results are unchanged.
func lexicalSearchSQL() string {
	return readScopeSQL + `
			, cand AS (
			  SELECT ki.id FROM knowledge_search_index si
			  JOIN knowledge_items ki ON (ki.workspace_id,ki.id)=(si.workspace_id,si.knowledge_item_id)
			  WHERE si.workspace_id=$1 AND si.git_sha=(SELECT sha FROM scope) AND ki.git_sha=(SELECT sha FROM scope)
			    AND si.document @@ (SELECT websearch_to_tsquery(get_current_ts_config(),$8))
			  UNION
			  SELECT ki.id FROM knowledge_items ki
			  WHERE ki.workspace_id=$1 AND ki.git_sha=(SELECT sha FROM scope) AND ki.title % $8
			  UNION
			  SELECT ki.id FROM knowledge_items ki
			  WHERE ki.workspace_id=$1 AND ki.git_sha=(SELECT sha FROM scope)
			    AND cardinality($10::text[])>0 AND ki.body ILIKE ANY($10::text[])
			)
			SELECT ki.uri, ki.title, ki.description, left(ki.body, 280), ki.git_sha, ki.path,
			       ki.item_type, ki.trust_tier, ki.stale, ki.warnings, ki.metadata, ki.last_reviewed_at
			FROM cand
			JOIN knowledge_items ki ON ki.workspace_id=$1 AND ki.id=cand.id
			JOIN knowledge_search_index si ON (ki.workspace_id,ki.id)=(si.workspace_id,si.knowledge_item_id)
			JOIN scope ON scope.sha = si.git_sha AND ki.git_sha = scope.sha
			WHERE si.workspace_id = $1
			  AND si.approved = true
			  AND si.status = 'stable'
			  AND ($2 <> 'published' OR coalesce(si.superseded_by, '') = '')` + itemServedSQL(11) + `
			  AND ($7 = '' OR ki.item_type = $7)
			  AND ($12::text = '' OR coalesce(ki.metadata->'lifecycle'->>'domain', ki.metadata->'data_access'->>'domain', '') = $12::text)
			ORDER BY ts_rank(si.document, (SELECT websearch_to_tsquery(get_current_ts_config(), $8))) DESC,
			         similarity(ki.title, $8) DESC,
			         ki.uri
			LIMIT $9
		`
}

func (s *Service) queryHits(ctx context.Context, scope readScope, rawQuery string, filter Filter, limit int, log bool) ([]Hit, ReleaseInfo, error) {
	raw := strings.TrimSpace(rawQuery)
	if raw == "" || utf8.RuneCountInString(raw) > 200 {
		return nil, ReleaseInfo{}, ErrInvalidQuery
	}
	logged := ""
	if log {
		logged = policy.RedactPII(policy.Redact(raw))
	}
	// Resolve explicit requests before searching so an inactive revision returns
	// the same error regardless of whether any terms would match.
	query := expandQuery(raw)
	idents := queryIdents(raw)
	if idents == nil {
		idents = []string{}
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 20 {
		limit = 20
	}
	var hits []Hit
	var release ReleaseInfo
	err := s.DB.WithWorkspaceRead(ctx, scope.workspace, func(ctx context.Context, tx pgx.Tx) error {
		info, ok, err := s.enter(ctx, tx, scope)
		if err != nil {
			return err
		}
		release = info
		if !ok || logged == "[redacted]" {
			return nil
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('pg_trgm.similarity_threshold','0.2',true)`); err != nil {
			return err
		}
		over := min(limit*3, 60)
		rows, err := tx.Query(ctx, lexicalSearchSQL(), append(scope.args(), filter.Type, query, over, likePatterns(idents), s.now(), filter.Domain)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var hit Hit
			var warnings, meta []byte
			var reviewed *time.Time
			if err := rows.Scan(&hit.URI, &hit.Title, &hit.Description, &hit.Snippet, &hit.Revision, &hit.Path,
				&hit.ItemType, &hit.TrustTier, &hit.Stale, &warnings, &meta, &reviewed); err != nil {
				return err
			}
			if hit.Revision != info.SHA {
				return ErrRevisionChanged
			}
			if reviewed != nil {
				hit.LastReviewed = reviewed.UTC().Format(time.RFC3339)
			}
			if hit.Warnings, err = storedWarnings(warnings); err != nil {
				return err
			}
			hit.Sources = sourceRefs(meta)
			if hit.Stale {
				hit.Warnings = appendUnique(hit.Warnings, "stale")
			}
			if !attachContract(&hit, meta, s.now()) || !attachLifecycle(&hit, meta, s.now()) {
				continue
			}
			hits = append(hits, hit)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, ReleaseInfo{}, err
	}
	if hits == nil {
		hits = []Hit{}
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	if log {
		if err := s.logQuery(ctx, scope.workspace, ReadLog{Operation: "search", Query: logged, Count: len(hits), URIs: hitURIs(hits)}); err != nil {
			return nil, ReleaseInfo{}, err
		}
	}
	return hits, release, nil
}

// requireAvailable refuses public reads while retrieval is disabled or the
// active release is quarantined. Reads use the same transaction as the query.
func requireAvailable(ctx context.Context, tx pgx.Tx, scope readScope) error {
	if scope.kind != "published" {
		return nil
	}
	var unavailable bool
	err := tx.QueryRow(ctx, `SELECT NOT (`+releaseServableSQL+`)
		FROM workspaces w WHERE w.id=$1`, scope.workspace).Scan(&unavailable)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if unavailable {
		return ErrUnavailable
	}
	return nil
}

// ReadLog is one attributed read in query_logs. Query must already be
// redacted. URIs name the returned items; item text is never logged.
type ReadLog struct {
	Operation string
	Query     string
	Count     int
	URIs      []string
}

// maxLoggedURIs bounds item_uris (the schema checks the same bound).
const maxLoggedURIs = 64

func hitURIs(hits []Hit) []string {
	uris := make([]string, 0, len(hits))
	for _, h := range hits {
		uris = append(uris, h.URI)
	}
	return uris
}

// logQuery appends one read to query_logs, attributed to the authenticated
// reader the transport put in ctx (audit.WithReader). Unattributed reads have
// an empty actor.
func (s *Service) logQuery(ctx context.Context, workspaceID string, rl ReadLog) error {
	reader, _ := audit.ReaderFrom(ctx)
	uris := make([]string, 0, len(rl.URIs))
	seen := map[string]bool{}
	for _, u := range rl.URIs {
		if seen[u] || len(uris) == maxLoggedURIs {
			continue
		}
		seen[u] = true
		uris = append(uris, truncate(u, 512))
	}
	if rl.Operation == "" {
		rl.Operation = "search"
	}
	return s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO query_logs (id, workspace_id, query_redacted, result_count, operation, actor, actor_role, client, item_uris)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`, uuid.New(), workspaceID, rl.Query, rl.Count, rl.Operation,
			truncate(reader.Actor, 256), truncate(reader.Role, 32), truncate(reader.Client, 32), uris)
		return err
	})
}

func truncate(v string, n int) string {
	if len(v) <= n {
		return v
	}
	for n > 0 && !utf8.RuneStart(v[n]) {
		n--
	}
	return v[:n]
}

func (s *Service) get(ctx context.Context, scope readScope, uri string) (Item, error) {
	var item Item
	err := s.DB.WithWorkspaceRead(ctx, scope.workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireAvailable(ctx, tx, scope); err != nil {
			return err
		}
		row := tx.QueryRow(ctx, readScopeSQL+`
			SELECT ki.uri, ki.title, ki.description, ki.body, ki.git_sha, ki.path,
			       ki.item_type, ki.trust_tier, ki.stale, ki.warnings, ki.metadata, ki.last_reviewed_at
			FROM knowledge_items ki
			JOIN scope ON scope.sha = ki.git_sha
			WHERE ki.workspace_id = $1 AND ki.uri = $7
			  AND ki.approved = true
			  AND ki.status = 'stable'
			  AND ($2 <> 'published' OR coalesce(ki.superseded_by, '') = '')`+itemServedSQL(8)+`
		`, append(scope.args(), uri, s.now())...)

		var warnings, meta []byte
		var reviewed *time.Time
		if err := row.Scan(&item.URI, &item.Title, &item.Description, &item.Body, &item.Revision, &item.Path,
			&item.ItemType, &item.TrustTier, &item.Stale, &warnings, &meta, &reviewed); err != nil {
			return err
		}
		if reviewed != nil {
			item.LastReviewed = reviewed.UTC().Format(time.RFC3339)
		}
		stored, err := storedWarnings(warnings)
		if err != nil {
			return err
		}
		item.Warnings = stored
		item.Sources = sourceRefs(meta)
		item.Snippet = clip(item.Body, 280)
		if !attachContract(&item.Hit, meta, s.now()) || !attachLifecycle(&item.Hit, meta, s.now()) {
			return pgx.ErrNoRows
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, err
	}
	return item, nil
}

func (s *Service) now() time.Time {
	if s.Now == nil {
		return time.Now().UTC()
	}
	return s.Now()
}

func documents(bundle *okf.Bundle, loaded []*skills.Skill, now time.Time, pol dataaccess.Policy, life lifecycle.Policy) []Document {
	prefix := bundle.URIPrefix
	if prefix == "" {
		prefix = "kb://bundle"
	}
	var docs []Document
	for _, concept := range bundle.Concepts {
		warnings := []string{}
		// A malformed stale_after is stale for good. A valid one is decided at
		// read time from metadata.stale_after (attachLifecycle), so an item
		// whose date passes after publication is reported stale without a
		// new release.
		if concept.StaleMalformed {
			warnings = append(warnings, "stale")
		}
		if concept.StatusUnknown {
			warnings = append(warnings, "unknown-status")
		}
		approved := concept.Status == "stable" && concept.SupersededBy == "" && !concept.StatusUnknown
		meta := map[string]any{"extensions": concept.Extensions}
		var sources []string
		for _, src := range concept.Sources {
			if src.Ignored || src.Resource == "" {
				continue
			}
			sources = append(sources, src.Resource)
		}
		meta["sources"] = sources
		if len(concept.Aliases) > 0 {
			meta["aliases"] = concept.Aliases
		}
		if !concept.StaleAfter.IsZero() {
			meta["stale_after"] = concept.StaleAfter.UTC().Format(time.RFC3339Nano)
		}
		itemType := "concept"
		contractDue := ""
		headings := strings.Join(concept.Headings, "\n")
		if dataaccess.IsDataAccess(concept) {
			itemType = "data-access"
			if contract, has, findings := dataaccess.CheckConcept(concept, nil, pol); !has || len(dataaccess.Errors(findings)) > 0 {
				// loadDocs refuses such a bundle, including a page with no
				// contract. This keeps a contract that was not validated out
				// of the approved set regardless.
				approved = false
				warnings = appendUnique(warnings, "invalid-contract")
			} else {
				contractDue = contract.ReviewDue
				view := dataaccess.NewView(contract, concept.Status, pol.Now)
				meta["data_access"] = view.Metadata()
				if expires, ok := contract.ReviewExpiry(pol); ok {
					meta["data_access_expires_at"] = expires.UTC().Format(time.RFC3339)
				}
				headings += "\n" + contract.SearchTerms()
				if view.ReviewOverdue {
					warnings = appendUnique(warnings, "contract-review-overdue")
				}
			}
		}
		uri := prefix + "/" + concept.ID
		stored := lifecycle.BuildStored(concept, lifecycle.FromConcept(concept, uri), itemType, life)
		if stored.ReviewDue == "" && contractDue != "" {
			// A contract's own review date is its review date. data-access contracts already
			// expires the page on it, so only the scheduler reads it here.
			stored.ReviewDue = contractDue
			stored.Missing = removeString(stored.Missing, "review_due")
			stored.Complete = len(stored.Missing) == 0
		}
		meta["lifecycle"] = stored
		docs = append(docs, Document{
			URI:          uri,
			ItemType:     itemType,
			ConceptType:  concept.Type,
			Title:        concept.Title,
			Description:  concept.Description,
			Body:         concept.Body,
			Path:         concept.Path,
			Status:       concept.Status,
			TrustTier:    concept.TrustTier,
			Approved:     approved,
			Superseded:   concept.SupersededBy,
			Stale:        concept.StaleMalformed,
			Warnings:     warnings,
			Headings:     headings,
			Aliases:      concept.Aliases,
			Metadata:     meta,
			LastReviewed: lifecycle.LastHumanReview(concept),
		})
	}
	for _, skill := range loaded {
		rel, err := filepath.Rel(bundle.Root, skill.Dir)
		if err != nil {
			rel = skill.Name
		}
		rel = filepath.ToSlash(rel)
		status, approved := "stable", true
		if skill.Metadata != nil && skill.Metadata["x-akf-status"] == "retired" {
			// A retire tombstone stays in Git and leaves the approved set.
			status, approved = "deprecated", false
		}
		docs = append(docs, Document{
			URI:         prefix + "/" + rel,
			ItemType:    "skill",
			ConceptType: "skill",
			Title:       skill.Name,
			Description: skill.Description,
			Body:        skill.Body,
			Path:        rel + "/SKILL.md",
			Status:      status,
			TrustTier:   "unverified",
			Approved:    approved,
			Headings:    "Procedure",
			// A skill's cited sources are linked and gated like a concept's,
			// so a revoked or erased source withdraws the skill too.
			Metadata: map[string]any{"license": skill.License, "metadata": skill.Metadata, "sources": skills.SourceResources(skill)},
		})
	}
	return docs
}

func sourceRefs(meta []byte) []string { return metaStrings(meta, "sources") }

// storedWarnings decodes the stored warnings of an item. No warnings is an
// empty list, never nil: a hit is sent to clients as is, and a list there is
// [] and not null.
func storedWarnings(raw []byte) ([]string, error) {
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// metaAliases is the stored aliases of an item.
func metaAliases(meta []byte) []string { return metaStrings(meta, "aliases") }

// metaStrings reads a list of strings from stored metadata. It is empty, never
// nil, when there is none.
func metaStrings(meta []byte, key string) []string {
	var decoded map[string]any
	if err := json.Unmarshal(meta, &decoded); err != nil {
		return []string{}
	}
	raw, _ := decoded[key].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

var identPattern = regexp.MustCompile(`[A-Za-z][a-z0-9]+[A-Z][A-Za-z0-9]*|[A-Za-z0-9]+(?:-[A-Za-z0-9]+){1,}`)

func queryIdents(query string) []string {
	return identPattern.FindAllString(query, -1)
}

func expandQuery(query string) string {
	lower := strings.ToLower(query)
	extra := ""
	if strings.Contains(lower, "dedupe") || strings.Contains(lower, "dedup") {
		extra = " deduplicate deduplication"
	}
	return query + extra
}

func appendUnique(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n])
}

func (s *Service) policy() dataaccess.Policy {
	pol := s.DataAccess
	if pol.Now.IsZero() {
		pol.Now = s.now()
	}
	return pol
}

// checkContracts refuses a bundle whose structured data-access contracts are
// invalid. The registry-dependent checks (source_ref, citations) belong to the
// publication gate, which holds the registry snapshot. Reindexing a tree that
// publication already validated repeats only the structural part.
func (s *Service) checkContracts(bundle *okf.Bundle) error {
	report := dataaccess.CheckBundle(bundle, nil, s.policy())
	if !report.Failed() {
		return nil
	}
	for _, d := range report.Diagnostics {
		if d.Severity == okf.SeverityError {
			return fmt.Errorf("data-access contract is invalid: %s: %s", d.Path, d.Message)
		}
	}
	return errors.New("data-access contract is invalid")
}

// dataAccessServedSQL is the read-time check on a structured contract. It runs
// in the same statement as the read, independently of publication: a contract
// is served only while it is workspace-scoped, workspace-shareable and inside
// its review window. A structured contract with no expiry is not served.
// Items that are not structured contracts are unaffected.
const dataAccessServedSQL = `
			  AND (ki.item_type <> 'data-access' OR ki.metadata->'data_access' IS NULL OR (
			        ki.metadata->'data_access'->>'classification' = 'workspace-shareable'
			    AND ki.metadata->'data_access'->>'scope' = 'workspace'
			    AND coalesce((ki.metadata->>'data_access_expires_at')::timestamptz > clock_timestamp(), false)))`

// attachContract adds the typed contract of a structured data-access item. It
// reports false when stored contract metadata does not decode: the item is
// then not served rather than served without its contract.
func attachContract(hit *Hit, meta []byte, now time.Time) bool {
	var decoded map[string]any
	if err := json.Unmarshal(meta, &decoded); err != nil {
		return false
	}
	raw, present := decoded["data_access"]
	if !present {
		return true
	}
	view := dataaccess.ViewFromMetadata(raw)
	if view == nil {
		return false
	}
	view.ReviewOverdue = view.Contract.ReviewOverdue(now)
	if view.ReviewOverdue {
		hit.Warnings = appendUnique(hit.Warnings, "contract-review-overdue")
	}
	hit.DataAccess = view
	return true
}

func likePatterns(idents []string) []string {
	out := make([]string, 0, len(idents))
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	for _, ident := range idents {
		if ident == "" {
			continue
		}
		out = append(out, "%"+replacer.Replace(ident)+"%")
	}
	return out
}

func removeString(list []string, drop string) []string {
	var out []string
	for _, v := range list {
		if v != drop {
			out = append(out, v)
		}
	}
	return out
}

// aliasText is the text an item's aliases are indexed as: one line each, so
// no alias runs into the next as a phrase.
func aliasText(aliases []string) string { return strings.Join(aliases, "\n") }
