package index

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ANNDimension is the width of the pgvector HNSW column. Other widths stay in
// the real[] cache and are scored in process.
const ANNDimension = 1536

var (
	// ErrInvalidSpec means an embedding spec cannot be stored or compared.
	ErrInvalidSpec = errors.New("invalid embedding spec")
	// ErrDimension means a vector's length is not the spec's dimension.
	ErrDimension = errors.New("embedding has the wrong dimension")
)

// EmbeddingSpec identifies one embedding space. A stored vector is valid only
// for the exact model, version and dimension that produced it, and for the
// exact section text whose digest it carries.
type EmbeddingSpec struct {
	Model   string
	Version string
	Dim     int
	// DataPolicy is the operator-approved policy id the text was sent under.
	DataPolicy string
}

// Valid reports whether the spec can be stored and compared.
func (s EmbeddingSpec) Valid() bool {
	return s.Model != "" && len(s.Model) <= 128 && s.Version != "" && len(s.Version) <= 64 && s.Dim >= 1 && s.Dim <= 4096
}

// EmbeddedHit is a visible section with the cosine similarity of its cached
// vector to the query vector, computed in SQL. The vector itself is not read.
type EmbeddedHit struct {
	SectionHit
	Cosine float64
}

// VectorPool is the visible, embedded sections of one query scope, read under
// the same gates as every other section read. Visible counts every visible
// section, so a caller can tell an incomplete index from a complete one.
type VectorPool struct {
	Release  ReleaseInfo
	Hits     []EmbeddedHit
	Visible  int
	Embedded int
	Capped   bool
}

// PendingSection is a visible section whose text has no cached embedding.
type PendingSection struct {
	Digest string
	Text   string
}

// EmbeddingRow is one vector to cache.
type EmbeddingRow struct {
	Digest string
	Vector []float32
}

// paramTouch references the parameters a statement would otherwise leave
// untyped, so one argument list serves every section statement.
const paramTouch = `
	  AND $9::int >= 0 AND cardinality($13::text[]) >= 0 AND $15::text IS NOT NULL`

const embeddedExistsSQL = `
	  AND EXISTS (SELECT 1 FROM knowledge_embeddings e
	      WHERE e.workspace_id = ki.workspace_id AND e.content_digest = sec.body_digest
	        AND e.model = $17::text AND e.model_version = $18::text AND e.dimension = $19::int)`

// cosineSQL is the exact cosine similarity of the cached real[] vector of a
// section and the query vector $20 (float8[]). It is the same float64
// arithmetic, in the same order, as a loop over the two vectors, and 0 when
// either vector has no length, so the score does not depend on where it was
// computed.
const cosineSQL = `
	       (SELECT coalesce(sum(u.a::float8 * u.b) / NULLIF(sqrt(sum(u.a::float8 * u.a::float8)) * sqrt(sum(u.b * u.b)), 0), 0)::float8
	        FROM knowledge_embeddings e, unnest(e.embedding, $20::float8[]) AS u(a, b)
	        WHERE e.workspace_id = ki.workspace_id AND e.content_digest = sec.body_digest
	          AND e.model = $17::text AND e.model_version = $18::text AND e.dimension = $19::int)`

// vectorFetch is how many of the nearest visible sections a read returns. The
// ranker keeps at most pool of them; the margin keeps the exact top pool when
// pgvector's single-precision distance orders two near-equal sections
// differently from the exact score.
func vectorFetch(pool, scanCap int) int {
	if pool <= 0 || pool > 500 {
		pool = 100
	}
	return min(scanCap, max(2*pool, pool+50))
}

// annWant is how many sections an ANN read must return to stand in for the
// exact scan: the exact scan's fetch, or every visible embedded section when
// there are fewer.
func annWant(pool, scanCap, embedded int) int {
	return min(vectorFetch(pool, scanCap), embedded)
}

func float64s(v []float32) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = float64(x)
	}
	return out
}

func (s *Service) vectorPool(ctx context.Context, scope readScope, q SectionQuery, spec EmbeddingSpec, scanCap int) (VectorPool, error) {
	var out VectorPool
	if !spec.Valid() {
		return out, ErrInvalidSpec
	}
	if scanCap <= 0 || scanCap > 5000 {
		scanCap = 2000
	}
	if spec.Dim == ANNDimension && len(q.QueryVector) == ANNDimension {
		ann, err := s.annPool(ctx, scope, q, spec, scanCap)
		if err != nil {
			return VectorPool{}, err
		}
		// An ANN read that found fewer visible sections than the exact scan
		// would return falls back to the exact scan. Vectors are keyed by
		// text digest and outlive releases, so many of the nearest stored
		// vectors can belong to sections that are not served at this
		// release, and a section whose vector is only in the real[] cache is
		// not in the index at all. A short ANN pool would lose recall
		// without any warning.
		if len(ann.Hits) > 0 && len(ann.Hits) >= annWant(q.Pool, scanCap, ann.Embedded) {
			return ann, nil
		}
	}
	scored := len(q.QueryVector) == spec.Dim
	query := []float64{}
	if scored {
		query = float64s(q.QueryVector)
	}
	args := append(scope.args(), nonNil(q.Types), "", vectorFetch(q.Pool, scanCap), []string{}, s.now(), q.Domain, []string{}, nonNil(q.URIs), "", "all",
		spec.Model, spec.Version, spec.Dim, query)
	err := s.DB.WithWorkspaceRead(ctx, scope.workspace, func(ctx context.Context, tx pgx.Tx) error {
		info, ok, err := s.enter(ctx, tx, scope)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		out.Release = info
		if out.Visible, out.Embedded, err = s.sectionCounts(ctx, tx, scope, info, q, spec, args); err != nil {
			return err
		}
		out.Capped = out.Embedded > scanCap
		// With a query vector of the stored dimension the scan keeps the
		// nearest sections, not the first by URI, and scores them in SQL: only
		// the section and its cosine leave the database, never a vector.
		order, qargs := `ki.uri, sec.ordinal`, args
		if scored {
			order = `(SELECT e.embedding::vector FROM knowledge_embeddings e
			         WHERE e.workspace_id = ki.workspace_id AND e.content_digest = sec.body_digest
			           AND e.model = $17::text AND e.model_version = $18::text AND e.dimension = $19::int) <=> $21::vector, ki.uri, sec.ordinal`
			qargs = append(qargs, vectorLiteral(q.QueryVector))
		}
		rows, err := tx.Query(ctx, readScopeSQL+`
			SELECT ki.uri, ki.title, ki.description, ki.git_sha, ki.path, ki.item_type, ki.trust_tier, ki.stale, ki.warnings, ki.metadata, ki.last_reviewed_at,
			       sec.ordinal, sec.section_id, sec.heading_path, sec.body, sec.body_digest, sec.byte_start, sec.byte_end, sec.legacy,
			       `+cosineSQL+`, sec.fence
			`+sectionFromSQL+paramTouch+embeddedExistsSQL+`
			ORDER BY `+order+`
			LIMIT $9`, qargs...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return s.scanEmbedded(rows, info, &out)
	})
	if err != nil {
		return VectorPool{}, err
	}
	return out, nil
}

// scanEmbedded reads section rows with their cosine into out. A row of any
// release but info's fails the read (KF-34).
func (s *Service) scanEmbedded(rows pgx.Rows, info ReleaseInfo, out *VectorPool) error {
	for rows.Next() {
		var h EmbeddedHit
		var warnings, meta []byte
		var reviewed *time.Time
		if err := rows.Scan(&h.URI, &h.Title, &h.Description, &h.Revision, &h.Path, &h.ItemType, &h.TrustTier, &h.Stale, &warnings, &meta, &reviewed,
			&h.Ordinal, &h.SectionID, &h.HeadingPath, &h.Text, &h.BodyDigest, &h.ByteStart, &h.ByteEnd, &h.Legacy, &h.Cosine, &h.Fence); err != nil {
			return err
		}
		if h.Revision != info.SHA {
			return ErrRevisionChanged
		}
		if !s.fillHit(&h.SectionHit, warnings, meta, reviewed) {
			continue
		}
		out.Hits = append(out.Hits, h)
	}
	return rows.Err()
}

// annSearchCap bounds hnsw.ef_search: pgvector accepts at most 1000.
const annSearchCap = 1000

// tuneANN widens the HNSW scan for this transaction only. ef_search bounds how
// many candidates one index scan returns before the workspace and spec filters
// run. Iterative scan (pgvector 0.8 and later) lets the scan go on past
// ef_search until the LIMIT is met by rows that pass those filters. Each
// setting runs in its own savepoint, so a pgvector that does not know a
// parameter leaves the read working, with the exact scan as the fallback.
func tuneANN(ctx context.Context, tx pgx.Tx, scanCap int) error {
	ef := min(max(scanCap, 40), annSearchCap)
	for _, set := range [][2]string{
		{"hnsw.ef_search", strconv.Itoa(ef)},
		{"hnsw.iterative_scan", "relaxed_order"},
	} {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := sp.Exec(ctx, `SELECT set_config($1, $2, true)`, set[0], set[1]); err != nil {
			if err := sp.Rollback(ctx); err != nil {
				return err
			}
			continue
		}
		if err := sp.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// annPool reads the nearest visible sections from the pgvector HNSW index.
// The index scan is restricted to the workspace and the embedding spec, and
// only sections visible at the read's release are returned. Embedded counts
// the visible sections that have a vector for the spec, as the exact scan
// does. An empty Hits means the caller should use the real[] scan.
func (s *Service) annPool(ctx context.Context, scope readScope, q SectionQuery, spec EmbeddingSpec, scanCap int) (VectorPool, error) {
	var out VectorPool
	literal := vectorLiteral(q.QueryVector)
	err := s.DB.WithWorkspaceRead(ctx, scope.workspace, func(ctx context.Context, tx pgx.Tx) error {
		info, ok, err := s.enter(ctx, tx, scope)
		if err != nil || !ok {
			return err
		}
		out.Release = info
		if err := tuneANN(ctx, tx, scanCap); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT content_digest FROM knowledge_ann_embeddings
			WHERE workspace_id=$1 AND model=$2 AND model_version=$3 AND dimension=$4
			ORDER BY embedding <=> $5::vector LIMIT $6`, scope.workspace, spec.Model, spec.Version, spec.Dim, literal, scanCap)
		if err != nil {
			return err
		}
		defer rows.Close()
		var digests []string
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				return err
			}
			digests = append(digests, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(digests) == 0 {
			return nil
		}
		args := append(scope.args(), nonNil(q.Types), "", scanCap, []string{}, s.now(), q.Domain, []string{}, nonNil(q.URIs), "", "all",
			spec.Model, spec.Version, spec.Dim, float64s(q.QueryVector), digests)
		if out.Visible, out.Embedded, err = s.sectionCounts(ctx, tx, scope, info, q, spec, args); err != nil {
			return err
		}
		out.Capped = out.Embedded > scanCap
		// One digest can be the text of several sections, so the digests can
		// map to more than scanCap sections. The cut keeps the nearest: column
		// 20 is the exact cosine.
		sec, err := tx.Query(ctx, readScopeSQL+`
			SELECT ki.uri, ki.title, ki.description, ki.git_sha, ki.path, ki.item_type, ki.trust_tier, ki.stale, ki.warnings, ki.metadata, ki.last_reviewed_at,
			       sec.ordinal, sec.section_id, sec.heading_path, sec.body, sec.body_digest, sec.byte_start, sec.byte_end, sec.legacy,
			       `+cosineSQL+`, sec.fence
			`+sectionFromSQL+paramTouch+embeddedExistsSQL+`
			  AND sec.body_digest = ANY($21::text[])
			ORDER BY 20 DESC, ki.uri, sec.ordinal
			LIMIT $9`, args...)
		if err != nil {
			return err
		}
		defer sec.Close()
		return s.scanEmbedded(sec, info, &out)
	})
	if err != nil {
		return VectorPool{}, err
	}
	return out, nil
}

func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// pendingEmbeddings lists visible, unembedded section texts. Only text that is
// served today is ever offered to an embedding provider. A section digest an
// operator erasure recorded in the ledger (erasure_requests.targets
// "embeddings") is never offered again: term erasure leaves the quoting item
// served until a Git change is published, and without this the next re-embed
// pass would send the erased text to the provider again.
func (s *Service) pendingEmbeddings(ctx context.Context, scope readScope, spec EmbeddingSpec, after string, limit int) ([]PendingSection, error) {
	if !spec.Valid() {
		return nil, ErrInvalidSpec
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	var out []PendingSection
	err := s.DB.WithWorkspaceRead(ctx, scope.workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, ok, err := s.enter(ctx, tx, scope)
		if err != nil || !ok {
			return err
		}
		rows, err := tx.Query(ctx, readScopeSQL+`
			SELECT DISTINCT ON (sec.body_digest) sec.body_digest, sec.body
			`+sectionFromSQL+paramTouch+`
			  AND NOT sec.legacy
			  AND sec.body_digest > $20::text
			  AND NOT EXISTS (SELECT 1 FROM erasure_requests er
			      WHERE er.workspace_id = ki.workspace_id AND er.targets->'embeddings' ? sec.body_digest)
			  AND NOT EXISTS (SELECT 1 FROM knowledge_embeddings e
			      WHERE e.workspace_id = ki.workspace_id AND e.content_digest = sec.body_digest
			        AND e.model = $17::text AND e.model_version = $18::text AND e.dimension = $19::int)
			ORDER BY sec.body_digest
			LIMIT $9`,
			append(scope.args(), []string{}, "", limit, []string{}, s.now(), "", []string{}, []string{}, "", "all", spec.Model, spec.Version, spec.Dim, after)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p PendingSection
			if err := rows.Scan(&p.Digest, &p.Text); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// storeEmbeddings caches vectors by content digest. A vector whose length is
// not the spec's dimension is refused rather than stored.
func (s *Service) storeEmbeddings(ctx context.Context, workspace string, spec EmbeddingSpec, rows []EmbeddingRow) error {
	if !spec.Valid() || strings.TrimSpace(spec.DataPolicy) == "" || len(spec.DataPolicy) > 64 {
		return ErrInvalidSpec
	}
	for _, r := range rows {
		if len(r.Vector) != spec.Dim {
			return ErrDimension
		}
	}
	defer s.counts.dropWorkspace(workspace)
	if len(rows) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, r := range rows {
		batch.Queue(`INSERT INTO knowledge_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
			VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`,
			workspace, r.Digest, spec.Model, spec.Version, spec.Dim, spec.DataPolicy, r.Vector)
		if spec.Dim == ANNDimension {
			batch.Queue(`INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
				VALUES ($1,$2,$3,$4,$5,$6,$7::vector) ON CONFLICT DO NOTHING`,
				workspace, r.Digest, spec.Model, spec.Version, spec.Dim, spec.DataPolicy, vectorLiteral(r.Vector))
		}
	}
	return s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		results := tx.SendBatch(ctx, batch)
		for range batch.Len() {
			if _, err := results.Exec(); err != nil {
				_ = results.Close() // the Exec error is the one to report
				return fmt.Errorf("store embeddings: %w", err)
			}
		}
		return results.Close()
	})
}

// VectorPool reads the embedded sections visible at the active release.
func (r PublishedReader) VectorPool(ctx context.Context, workspace, session string, q SectionQuery, spec EmbeddingSpec, scanCap int) (VectorPool, error) {
	return r.service.vectorPool(ctx, readScope{workspace: workspace, kind: "published", session: session, fixture: r.service.fixture}, q, spec, scanCap)
}

// VectorPool reads the embedded sections of the bound candidate or baseline.
func (r EvaluationReader) VectorPool(ctx context.Context, q SectionQuery, spec EmbeddingSpec, scanCap int) (VectorPool, error) {
	return r.service.vectorPool(ctx, r.scope, q, spec, scanCap)
}

// PendingEmbeddings lists served section texts at the active release that have
// no cached vector for spec.
func (r PublishedReader) PendingEmbeddings(ctx context.Context, workspace string, spec EmbeddingSpec, after string, limit int) ([]PendingSection, error) {
	return r.service.pendingEmbeddings(ctx, readScope{workspace: workspace, kind: "published", fixture: r.service.fixture}, spec, after, limit)
}

// PendingEmbeddings lists served section texts of the bound candidate or baseline.
func (r EvaluationReader) PendingEmbeddings(ctx context.Context, spec EmbeddingSpec, after string, limit int) ([]PendingSection, error) {
	return r.service.pendingEmbeddings(ctx, r.scope, spec, after, limit)
}

// StoreEmbeddings caches vectors for the workspace of the bound scope.
func (r EvaluationReader) StoreEmbeddings(ctx context.Context, spec EmbeddingSpec, rows []EmbeddingRow) error {
	return r.service.storeEmbeddings(ctx, r.scope.workspace, spec, rows)
}

// StoreEmbeddings caches vectors for a workspace.
func (r PublishedReader) StoreEmbeddings(ctx context.Context, workspace string, spec EmbeddingSpec, rows []EmbeddingRow) error {
	return r.service.storeEmbeddings(ctx, workspace, spec, rows)
}

// DeleteEmbeddingsTx removes the cached vectors (real[] and pgvector) of the
// given section digests in the caller's transaction, for every model. Erasure
// uses it. It returns the number of rows removed across both tables.
func DeleteEmbeddingsTx(ctx context.Context, tx pgx.Tx, workspace string, digests []string) (int64, error) {
	if len(digests) == 0 {
		return 0, nil
	}
	var total int64
	for _, table := range []string{"knowledge_embeddings", "knowledge_ann_embeddings"} {
		tag, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE workspace_id=$1 AND content_digest = ANY($2::text[])`, workspace, digests)
		if err != nil {
			return total, err
		}
		total += tag.RowsAffected()
	}
	return total, nil
}
