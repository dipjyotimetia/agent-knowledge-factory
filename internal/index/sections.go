package index

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// ErrRevisionChanged means a read pinned to a release session found that the
// workspace's active release is no longer that release, or that a row it read
// does not belong to the release the read was checked against. The caller must
// restart its session. It is never answered from another release (KF-34).
var ErrRevisionChanged = errors.New("the active release changed")

// ReleaseInfo identifies the release a read was answered from. SessionID is
// what a caller sends back as release_session_id to pin later reads to it: the
// immutable release ID, or the SHA for a fixture workspace that has no release
// record.
type ReleaseInfo struct {
	SHA       string `json:"release_sha"`
	ID        string `json:"release_id,omitempty"`
	SessionID string `json:"release_session_id"`
}

func releaseInfo(sha, id string) ReleaseInfo {
	info := ReleaseInfo{SHA: sha, ID: id, SessionID: id}
	if id == "" {
		info.SessionID = "sha:" + sha
	}
	return info
}

// SectionQuery is a validated, bounded request for ranked sections. Every
// field is data: Terms and Idents are matched as SQL parameters and never
// concatenated into a statement.
type SectionQuery struct {
	// Text is the redaction-checked query as the caller wrote it.
	Text string
	// Tsquery is an OR query of sanitised lexemes, used to match sections.
	Tsquery string
	// Terms are the distinct lexemes coverage is computed over.
	Terms []string
	// Idents are exact symbol candidates (field names, subjects, flags).
	Idents []string
	// Types restricts item types. Empty means every type.
	Types  []string
	Domain string
	// Pool bounds the rows read. It is the only bound on the work a query does.
	Pool int
	// Probe runs the availability, revision and session checks and reads no rows.
	Probe bool
	// Mode is "match" (default), "refs" (the first sections of the URIs),
	// "caveats" (caveat sections of the URIs) or "all" (every visible section).
	Mode string
	URIs []string
	// QueryVector is set by the vector fusion path. When its length is
	// ANNDimension the nearest neighbours are read from the pgvector index.
	QueryVector []float32
}

// SectionHit is one section of one served item, with the lexical features the
// ranker combines. The embedded Hit carries the item's provenance, warnings,
// lifecycle and typed contract, rebuilt by the same code that serves a get.
type SectionHit struct {
	Hit
	Ordinal    int
	Text       string
	BodyDigest string
	ByteStart  int
	ByteEnd    int
	// Legacy is true for an item with no section rows (its body yields none).
	// Its single section is a bounded prefix and is labelled so a caller can
	// see that.
	Legacy bool
	// Fence is the opening line of the fenced code block Text starts inside,
	// or "" (sections.Section.Fence). Text is still the exact bytes.
	Fence        string
	Lex          float64
	TitleSim     float64
	Idents       int
	TermsTotal   int
	TermsMatched int
	// SectionMatched counts query terms found in the section itself, not only
	// in the item's title.
	SectionMatched int
}

// Conflict is an open claim conflict that names an item. Only its identity and
// reason code are exposed.
type Conflict struct {
	ID     string   `json:"id"`
	Reason string   `json:"reason"`
	URIs   []string `json:"uris"`
}

// SectionPool is the visible candidate set for one query. Everything in it has
// already passed the approval, release, lifecycle, withdrawal and source gates
// in the same statement that read it.
type SectionPool struct {
	Release   ReleaseInfo
	Hits      []SectionHit
	Saturated bool
	Conflicts []Conflict
}

const caveatHeadings = `(caveat|limitation|warning|exception|known issue|do not|must not|deprecat)`

// sectionFromSQL is the one visibility statement every section read shares:
// published, pinned baseline, private candidate and fixture. Withdrawal,
// quarantine, source revocation, expiry and the data-access window are applied
// here, before ranking and before any count.
//
// The match vectors are read from the section row, built at index time with
// the workspace's text-search configuration. An item whose body yields no
// section (for example a body that is only headings) reads its item vector as
// one bounded section and is labelled sections-not-indexed.
//
// Under FORCE ROW LEVEL SECURITY the full-text and trigram operators are not
// leakproof, so PostgreSQL does not use a GIN index for them on the app role:
// this statement reads the release's sections, and the stored vectors are what
// keep that read cheap (ADR 0018).
var sectionFromSQL = `
	FROM knowledge_items ki
	JOIN knowledge_search_index si ON (ki.workspace_id,ki.id) = (si.workspace_id,si.knowledge_item_id)
	JOIN scope ON scope.sha = si.git_sha AND ki.git_sha = scope.sha
	CROSS JOIN LATERAL (
		SELECT s.ordinal, s.section_id, s.heading_path, s.body, s.body_digest, s.byte_start, s.byte_end, false AS legacy,
		       s.search_section AS sdoc, s.search_document AS mdoc, s.fence
		FROM knowledge_sections s WHERE s.workspace_id = ki.workspace_id AND s.knowledge_item_id = ki.id
		UNION ALL
		SELECT 0, 's0-' || left(d.digest, 12), '', left(ki.body, 1500), d.digest, 0, octet_length(left(ki.body, 1500)), true,
		       si.document, si.document || setweight(to_tsvector(get_current_ts_config(), ki.title), 'A') || setweight(to_tsvector(get_current_ts_config(), ki.description), 'B'), ''
		FROM (SELECT encode(sha256(convert_to(left(ki.body, 1500), 'UTF8')), 'hex') AS digest) d
		WHERE ki.body <> '' AND NOT EXISTS (
			SELECT 1 FROM knowledge_sections s WHERE s.workspace_id = ki.workspace_id AND s.knowledge_item_id = ki.id)
	) sec
	CROSS JOIN LATERAL (
		SELECT (SELECT to_tsquery(get_current_ts_config(), $8)) AS tsq,
		       (SELECT count(*) FROM unnest($10::text[]) AS ident
		         WHERE ident <> '' AND position(lower(ident) in lower(sec.body || ' ' || sec.heading_path || ' ' || ki.title)) > 0) AS idents
	) m
	WHERE si.workspace_id = $1 AND ki.workspace_id = $1
	  AND si.approved = true AND ki.approved = true
	  AND si.status = 'stable' AND ki.status = 'stable'
	  AND ($2 <> 'published' OR (coalesce(si.superseded_by, '') = '' AND coalesce(ki.superseded_by, '') = ''))` +
	itemServedSQL(11) + `
	  AND (cardinality($7::text[]) = 0 OR ki.item_type = ANY($7::text[]))
	  AND ($12::text = '' OR coalesce(ki.metadata->'lifecycle'->>'domain', ki.metadata->'data_access'->>'domain', '') = $12::text)
	  AND (cardinality($14::text[]) = 0 OR ki.uri = ANY($14::text[]))
	  AND (CASE $16::text
	        WHEN 'match' THEN (sec.mdoc @@ m.tsq OR ki.title % $15 OR EXISTS (
	          SELECT 1 FROM unnest($10::text[]) AS ident,
	            LATERAL (SELECT '%' || replace(replace(replace(ident, '\', '\\'), '%', '\%'), '_', '\_') || '%' AS pat) lp
	          WHERE ident <> '' AND (sec.body ILIKE lp.pat OR sec.heading_path ILIKE lp.pat OR ki.title ILIKE lp.pat)))
	        WHEN 'all' THEN true
	        WHEN 'refs' THEN sec.ordinal < 3
	        ELSE sec.heading_path ~* '` + caveatHeadings + `' END)`

var sectionPoolSQL = `
	SELECT p.uri, p.title, p.description, p.git_sha, p.path, p.item_type, p.trust_tier, p.stale, p.warnings, p.metadata, p.last_reviewed_at,
	       p.ordinal, p.section_id, p.heading_path, p.body, p.body_digest, p.byte_start, p.byte_end, p.legacy, p.fence, p.lex, p.tsim, p.idents,
	       (SELECT count(*) FROM unnest($13::text[]) AS t WHERE numnode(to_tsquery(get_current_ts_config(), t)) > 0)::int,
	       (SELECT count(*) FROM unnest($13::text[]) AS t WHERE numnode(to_tsquery(get_current_ts_config(), t)) > 0 AND p.mdoc @@ to_tsquery(get_current_ts_config(), t))::int,
	       (SELECT count(*) FROM unnest($13::text[]) AS t WHERE numnode(to_tsquery(get_current_ts_config(), t)) > 0 AND p.sdoc @@ to_tsquery(get_current_ts_config(), t))::int
	FROM (
		SELECT ki.uri, ki.title, ki.description, ki.git_sha, ki.path, ki.item_type, ki.trust_tier, ki.stale, ki.warnings, ki.metadata, ki.last_reviewed_at,
		       sec.ordinal, sec.section_id, sec.heading_path, sec.body, sec.body_digest, sec.byte_start, sec.byte_end, sec.legacy, sec.fence,
		       sec.mdoc, sec.sdoc,
		       coalesce(ts_rank_cd('{0.1,0.2,0.4,1.0}'::float4[], sec.mdoc, m.tsq, 32), 0)::float8 AS lex,
		       similarity(ki.title, $15::text)::float8 AS tsim,
		       m.idents::int AS idents
` + sectionFromSQL + `
		ORDER BY m.idents DESC, lex DESC, tsim DESC, ki.uri, sec.ordinal
		LIMIT $9
	) p
	ORDER BY p.idents DESC, p.lex DESC, p.tsim DESC, p.uri, p.ordinal`

const sectionConflictSQL = `
	SELECT c.id::text, c.reason_code, c.knowledge_uris
	FROM claim_conflicts c, scope
	WHERE c.workspace_id = $1 AND c.status <> 'resolved' AND c.knowledge_uris && $7::text[]
	  AND scope.release_id IS NOT NULL AND c.last_release_id = scope.release_id
	ORDER BY c.id`

// sectionPool reads the visible sections for q. It is the only place section
// retrieval touches the database, so every reader goes through the same gates.
func (s *Service) sectionPool(ctx context.Context, scope readScope, q SectionQuery) (SectionPool, error) {
	var pool SectionPool
	if q.Mode == "" {
		q.Mode = "match"
	}
	if q.Pool <= 0 || q.Pool > 500 {
		q.Pool = 100
	}
	types, uris, terms, idents := nonNil(q.Types), nonNil(q.URIs), nonNil(q.Terms), nonNil(q.Idents)
	err := s.DB.WithWorkspaceRead(ctx, scope.workspace, func(ctx context.Context, tx pgx.Tx) error {
		info, ok, err := s.enter(ctx, tx, scope)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		pool.Release = info
		if s.hooks.afterEnter != nil {
			s.hooks.afterEnter()
		}
		if q.Probe {
			return nil
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('pg_trgm.similarity_threshold','0.2',true)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, readScopeSQL+sectionPoolSQL,
			append(scope.args(), types, q.Tsquery, q.Pool, idents, s.now(), q.Domain, terms, uris, q.Text, q.Mode)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := map[string]bool{}
		var urisSeen []string
		for rows.Next() {
			var h SectionHit
			var warnings, meta []byte
			var reviewed *time.Time
			if err := rows.Scan(&h.URI, &h.Title, &h.Description, &h.Revision, &h.Path, &h.ItemType, &h.TrustTier, &h.Stale, &warnings, &meta, &reviewed,
				&h.Ordinal, &h.SectionID, &h.HeadingPath, &h.Text, &h.BodyDigest, &h.ByteStart, &h.ByteEnd, &h.Legacy, &h.Fence,
				&h.Lex, &h.TitleSim, &h.Idents, &h.TermsTotal, &h.TermsMatched, &h.SectionMatched); err != nil {
				return err
			}
			if h.Revision != info.SHA {
				return ErrRevisionChanged
			}
			if !s.fillHit(&h, warnings, meta, reviewed) {
				continue
			}
			pool.Hits = append(pool.Hits, h)
			if !seen[h.URI] {
				seen[h.URI] = true
				urisSeen = append(urisSeen, h.URI)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		pool.Saturated = len(pool.Hits) >= q.Pool
		if len(urisSeen) == 0 {
			return nil
		}
		return s.readConflicts(ctx, tx, scope, urisSeen, &pool)
	})
	if err != nil {
		return SectionPool{}, err
	}
	return pool, nil
}

// fillHit decodes the stored item columns of a section row. It reports false
// when the stored metadata does not decode: the item is then not served.
func (s *Service) fillHit(h *SectionHit, warnings, meta []byte, reviewed *time.Time) bool {
	if reviewed != nil {
		h.LastReviewed = reviewed.UTC().Format(time.RFC3339)
	}
	if err := json.Unmarshal(warnings, &h.Warnings); err != nil {
		return false
	}
	h.Sources = sourceRefs(meta)
	if h.Stale {
		h.Warnings = appendUnique(h.Warnings, "stale")
	}
	if h.Legacy {
		h.Warnings = appendUnique(h.Warnings, "sections-not-indexed")
	}
	if !attachContract(&h.Hit, meta, s.now()) || !attachLifecycle(&h.Hit, meta, s.now()) {
		return false
	}
	h.Snippet = clip(h.Text, 280)
	return true
}

func (s *Service) readConflicts(ctx context.Context, tx pgx.Tx, scope readScope, uris []string, pool *SectionPool) error {
	rows, err := tx.Query(ctx, readScopeSQL+sectionConflictSQL, append(scope.args(), uris)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c Conflict
		if err := rows.Scan(&c.ID, &c.Reason, &c.URIs); err != nil {
			return err
		}
		pool.Conflicts = append(pool.Conflicts, c)
	}
	return rows.Err()
}

// enter applies the availability, revision and session rules of a read and
// returns the release it is answered from. ok is false when the scope selects
// no revision, which is an empty result and not an error, as before.
func (s *Service) enter(ctx context.Context, tx pgx.Tx, scope readScope) (ReleaseInfo, bool, error) {
	if err := requireAvailable(ctx, tx, scope); err != nil {
		return ReleaseInfo{}, false, err
	}
	// The text-search configuration is set for the read's transaction, so the
	// query is parsed with the configuration the stored vectors were built
	// with. set_config refuses a name that is not an installed pg_ts_config.
	if _, err := tx.Exec(ctx, `SELECT set_config('default_text_search_config', $1, true)`, s.tsConfig()); err != nil {
		return ReleaseInfo{}, false, err
	}
	if scope.kind == "published" {
		// Every read runs in one REPEATABLE READ transaction
		// (postgres.WithWorkspaceRead), so this check and every later
		// statement of the read see the same snapshot: the same pointer and
		// the rows of that pointer. A promote, switch or rollback that commits
		// during the read is not seen by it, and the read answers wholly from
		// the release it checked. No lock is taken, so a read never waits for
		// a writer and a writer never waits for reads (KF-34; ADR 0018).
		var current string
		if err := tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id=$1`, scope.workspace).Scan(&current); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ReleaseInfo{}, false, ErrNotFound
			}
			return ReleaseInfo{}, false, err
		}
		if scope.revision != "" && current != scope.revision {
			return ReleaseInfo{}, false, ErrNotFound
		}
	}
	if scope.kind == "published" && scope.revision != "" {
		var authorized *string
		if err := tx.QueryRow(ctx, readScopeSQL+`SELECT sha FROM scope`, scope.args()...).Scan(&authorized); err != nil {
			return ReleaseInfo{}, false, err
		}
		if authorized == nil {
			return ReleaseInfo{}, false, ErrNotFound
		}
	}
	var sha, id *string
	err := tx.QueryRow(ctx, readScopeSQL+`SELECT sha, release_id::text FROM scope`, scope.args()...).Scan(&sha, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReleaseInfo{}, false, nil
	}
	if err != nil {
		return ReleaseInfo{}, false, err
	}
	if sha == nil {
		if scope.session != "" {
			return ReleaseInfo{}, false, ErrRevisionChanged
		}
		return ReleaseInfo{}, false, nil
	}
	rid := ""
	if id != nil {
		rid = *id
	}
	info := releaseInfo(*sha, rid)
	// The session is compared with the release in the same transaction as the
	// read. A session cannot name a historical or candidate release: it only
	// succeeds while it is the active one.
	if scope.session != "" && scope.session != info.SessionID {
		return ReleaseInfo{}, false, ErrRevisionChanged
	}
	return info, true, nil
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// SectionPool returns the visible sections for q at the active release. A
// non-empty session pins the read to the release that issued it.
func (r PublishedReader) SectionPool(ctx context.Context, workspace, session string, q SectionQuery) (SectionPool, error) {
	return r.service.sectionPool(ctx, readScope{workspace: workspace, kind: "published", session: session, fixture: r.service.fixture}, q)
}

// SectionPool returns the visible sections of the bound candidate or baseline.
// It applies the same statement, filters and limits as the published reader.
func (r EvaluationReader) SectionPool(ctx context.Context, q SectionQuery) (SectionPool, error) {
	return r.service.sectionPool(ctx, r.scope, q)
}

// LogQuery records a redacted query, its result count and the returned item
// URIs, attributed to the reader in ctx. A query that holds a secret is stored
// as [redacted] and never as text; personal data is masked.
func (r PublishedReader) LogQuery(ctx context.Context, workspace string, rl ReadLog) error {
	rl.Query = policy.RedactPII(policy.Redact(strings.TrimSpace(rl.Query)))
	return r.service.logQuery(ctx, workspace, rl)
}

// insertSections writes the sections of one item. They are derived from the
// body that was just written, so a rebuild reproduces them. The stored match
// vectors are built here with the workspace's text-search configuration: the
// section vector (heading A, body C) and the match vector, which adds the
// item title (A) and description (B), as section search reads them.
func insertSections(ctx context.Context, tx pgx.Tx, workspace string, itemID any, doc Document, maxBytes int, tsConfig string) error {
	secs := sections.Split(doc.Body, maxBytes)
	if len(secs) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, sec := range secs {
		batch.Queue(`INSERT INTO knowledge_sections (workspace_id, knowledge_item_id, ordinal, section_id, heading_path, body, body_digest, byte_start, byte_end,
				search_config, search_section, search_document, fence)
			SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9, $10, v.sdoc,
			       v.sdoc || setweight(to_tsvector($10::regconfig, $11::text), 'A') || setweight(to_tsvector($10::regconfig, $12::text), 'B'), $13
			FROM (SELECT setweight(to_tsvector($10::regconfig, $5::text), 'A') || setweight(to_tsvector($10::regconfig, $6::text), 'C') AS sdoc) v`,
			workspace, itemID, sec.Ordinal, sec.ID, sec.HeadingPath, sec.Text, sec.Digest, sec.Start, sec.End, tsConfig, doc.Title, doc.Description, sec.Fence)
	}
	results := tx.SendBatch(ctx, batch)
	for range secs {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}

// PolicyVersion is the lifecycle and authority policy version retrieval is
// served under.
func (s *Service) PolicyVersion() string { return s.Lifecycle.Version() }

// PolicyVersion is the lifecycle and authority policy version of the reader.
func (r PublishedReader) PolicyVersion() string { return r.service.PolicyVersion() }

// PolicyVersion is the lifecycle and authority policy version of the reader.
func (r EvaluationReader) PolicyVersion() string { return r.service.PolicyVersion() }

// insertEdges writes the knowledge edges of one item (ADR 0024). They hang
// off the item row like its sections, so they are staged, promoted, rolled
// back and pruned with it. Only URIs, section ids and key digests are stored.
func insertEdges(ctx context.Context, tx pgx.Tx, workspace string, itemID any, edges []graph.Edge) error {
	if len(edges) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, e := range edges {
		batch.Queue(`INSERT INTO knowledge_edges (workspace_id, knowledge_item_id, ordinal, kind, target_uri, section_id, key_digest)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, workspace, itemID, e.Ordinal, e.Kind, e.Target, e.SectionID, e.KeyDigest)
	}
	results := tx.SendBatch(ctx, batch)
	for range edges {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}
