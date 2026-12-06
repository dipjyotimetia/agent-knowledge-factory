package retrieval_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// promotingSource runs promote between the lexical and the vector read of one
// query, as a publish that lands mid-request would.
type promotingSource struct {
	retrieval.Source
	promote func()
	done    bool
}

func (p *promotingSource) Vectors(ctx context.Context, q index.SectionQuery, spec index.EmbeddingSpec, scanCap int, session string) (index.VectorPool, error) {
	if !p.done {
		p.done = true
		p.promote()
	}
	return p.Source.Vectors(ctx, q, spec, scanCap, session)
}

// 34-E: the lexical and the vector pool are read in separate transactions. A
// release that becomes active between them must not be fused into an answer
// that names the earlier release.
func Test34EFusionRefusesPoolsFromTwoReleases(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	e := vectorEngine(newFake(), "workspace-shareable-v1", false)
	ctx := context.Background()
	if _, _, err := e.EmbedPending(ctx, src, 100); err != nil {
		t.Fatal(err)
	}
	// The same texts under a new commit: the cached vectors are reused, so the
	// vector pool of the new release is not empty.
	wrapped := &promotingSource{Source: src, promote: func() { r.install(vectorTree()) }}
	_, err := e.Search(ctx, wrapped, retrieval.SearchRequest{Query: "retail daily limit send"})
	if !errors.Is(err, index.ErrRevisionChanged) {
		t.Fatalf("fused across releases: %v", err)
	}
	// Without a publish in between the same query is answered.
	if res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "retail daily limit send"}); err != nil || len(res.Results) == 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

// 34-E: another workspace's nearer vectors must not hide this one's. The ANN
// read uses the HNSW index under forced row-level security, restricted to the
// workspace and the spec. HNSW is approximate: with this test double's sparse
// vectors the graph can leave this workspace's rows unreachable, so the test
// does not require the index to find them. It requires the answer to be right
// either way, which the short-pool fallback to the exact scan guarantees
// (ADR 0022).
func Test34EANNIsNotStarvedByOtherWorkspaces(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	f := newFake()
	f.spec.Model = "fake-ann-" + uuid.NewString()[:8]
	f.spec.Dim = index.ANNDimension
	e := vectorEngine(f, "workspace-shareable-v1", true)
	ctx := context.Background()
	// The read connection prefers the HNSW index, as it does on a large table.
	db, err := postgres.Open(ctx, testutil.AppDSN()+"&options=-c%20enable_seqscan%3Doff%20-c%20enable_sort%3Doff")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	svc := index.New(db)
	svc.Now = r.reader(retrieval.DefaultConfig()).Now
	svc.Lifecycle = r.pol
	src := retrieval.PublishedSource(svc, r.ws)
	stored, _, err := e.EmbedPending(ctx, src, 100)
	if err != nil || stored == 0 {
		t.Fatalf("embed: %d %v", stored, err)
	}
	query := "retail daily limit send"
	vecs, err := f.Embed(ctx, []string{query})
	if err != nil {
		t.Fatal(err)
	}
	// Another workspace holds many vectors nearer to the query than any
	// section of this workspace (cosine about 0.93 against 0.83): the query
	// plus small dense noise, distinct per row.
	other := "ret-other-" + uuid.NewString()[:8]
	if err := r.admin.CreateWorkspace(ctx, postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	if err := r.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		for i := range 120 {
			v := append([]float32(nil), vecs[0]...)
			for j := range v {
				v[j] += float32(0.01 * math.Sin(float64(i*1543+j*7919)))
			}
			sum := sha256.Sum256(fmt.Appendf(nil, "other-%d", i))
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
				VALUES ($1,$2,$3,$4,$5,'p',$6::vector)`, other, hex.EncodeToString(sum[:]), f.spec.Model, f.spec.Version, f.spec.Dim, vecLiteral(v)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The ANN read plans an HNSW index scan for the app role, under forced
	// row-level security, with the workspace and spec filters.
	if err := db.WithWorkspaceRead(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		const annSQL = `SELECT content_digest FROM knowledge_ann_embeddings
			WHERE workspace_id=$1 AND model=$2 AND model_version=$3 AND dimension=$4
			ORDER BY embedding <=> $5::vector LIMIT 100`
		var plan strings.Builder
		rows, err := tx.Query(ctx, `EXPLAIN `+annSQL, r.ws, f.spec.Model, f.spec.Version, f.spec.Dim, vecLiteral(vecs[0]))
		if err != nil {
			return err
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !strings.Contains(plan.String(), "knowledge_ann_embeddings_hnsw") {
			return fmt.Errorf("the ANN read does not use the HNSW index:\n%s", plan.String())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil {
		t.Fatalf("strict vector search failed: %v", err)
	}
	if res.Mode != "vector" || len(res.Results) == 0 || res.Results[0].URI != "kb://t/limits" {
		t.Fatalf("mode=%s warnings=%v results=%+v", res.Mode, res.Warnings, res.Results)
	}
	// One section was withheld from the provider, so the index is incomplete,
	// counted over this workspace's visible sections only.
	if join(res.Warnings) != "vector-index-incomplete" {
		t.Fatalf("warnings %v", res.Warnings)
	}
}

// ADR 0022: an ANN read that returns fewer visible sections than the exact
// scan would falls back to the exact scan. Here one section's vector is only in
// the real[] cache, as a vector that never reached the ANN table would be, so the HNSW
// index cannot return it.
func TestANNShortPoolFallsBackToExactScan(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	f := newFake()
	f.spec.Model = "fake-ann-" + uuid.NewString()[:8]
	f.spec.Dim = index.ANNDimension
	e := vectorEngine(f, "workspace-shareable-v1", true)
	ctx := context.Background()
	// The default plan reads this small ANN table exactly, so the ANN query
	// returns every stored vector of the workspace and only the deleted one
	// is missing. (A forced HNSW scan of the shared test index can return
	// nothing, because other tests store many identical vectors, and nothing
	// already falls back.)
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	if stored, _, err := e.EmbedPending(ctx, src, 100); err != nil || stored < 2 {
		t.Fatalf("embed: %d %v", stored, err)
	}
	vecs, err := f.Embed(ctx, []string{"retail daily limit send"})
	if err != nil {
		t.Fatal(err)
	}
	spec := f.Spec()
	spec.DataPolicy = "workspace-shareable-v1"
	sq := index.SectionQuery{QueryVector: vecs[0], Pool: 20}
	full, err := src.Vectors(ctx, sq, spec, 2000, "")
	if err != nil || len(full.Hits) < 2 {
		t.Fatalf("pool before: %d hits, %v", len(full.Hits), err)
	}
	dropped := full.Hits[0].BodyDigest
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM knowledge_ann_embeddings WHERE workspace_id=$1 AND content_digest=$2 AND model=$3`, r.ws, dropped, spec.Model)
		if err == nil && tag.RowsAffected() != 1 {
			err = fmt.Errorf("deleted %d ANN rows", tag.RowsAffected())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after, err := src.Vectors(ctx, sq, spec, 2000, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Hits) != len(full.Hits) {
		t.Fatalf("pool shrank from %d to %d sections", len(full.Hits), len(after.Hits))
	}
	found := false
	for _, h := range after.Hits {
		found = found || h.BodyDigest == dropped
	}
	if !found {
		t.Fatalf("section %s with no ANN vector is missing from the pool", dropped)
	}
}

// ADR 0022: an ANN read keeps the nearest sections when it has to cut. Here
// two pages share one text, so the two nearest digests map to three sections,
// one more than the scan cap. The cut must drop the farther shared text, not
// the nearest section because its URI sorts last.
func TestANNCutKeepsTheNearestSections(t *testing.T) {
	r := newRig(t)
	shared := "# Backoff\n\nAfter a 429 response wait for the Retry-After header.\n"
	r.install(map[string]string{
		"aa.md": page("Backoff A", owned, shared),
		"ab.md": page("Backoff B", owned, shared),
		"zz.md": page("Payment ceilings", owned, "# Ceilings\n\nA retail customer may send 10,000 AUD each day.\n"),
	})
	f := newFake()
	f.spec.Model = "fake-ann-" + uuid.NewString()[:8]
	f.spec.Dim = index.ANNDimension
	e := vectorEngine(f, "workspace-shareable-v1", true)
	ctx := context.Background()
	// The default plan reads this small ANN table exactly (see
	// TestANNShortPoolFallsBackToExactScan).
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	if stored, _, err := e.EmbedPending(ctx, src, 100); err != nil || stored < 2 {
		t.Fatalf("embed: %d %v", stored, err)
	}
	vecs, err := f.Embed(ctx, []string{"retail daily limit send"})
	if err != nil {
		t.Fatal(err)
	}
	spec := f.Spec()
	spec.DataPolicy = "workspace-shareable-v1"
	pool, err := src.Vectors(ctx, index.SectionQuery{QueryVector: vecs[0], Pool: 2}, spec, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	var uris []string
	for _, h := range pool.Hits {
		uris = append(uris, h.URI)
	}
	if len(pool.Hits) != 2 || pool.Hits[0].URI != "kb://t/zz" {
		t.Fatalf("pool %v, want the nearest section kb://t/zz first and one shared section", uris)
	}
}

func vecLiteral(v []float32) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(float64(x), 'f', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}
