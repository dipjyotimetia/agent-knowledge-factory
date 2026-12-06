package retrieval_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

// 34-E: the HNSW path scans only the workspace and the spec, past the default
// ef_search, and falls back to the exact scan when nothing it found is
// visible. Another workspace's nearer vectors must not hide this one's.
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
	if stored, _, err := e.EmbedPending(ctx, src, 100); err != nil || stored == 0 {
		t.Fatalf("embed: %d %v", stored, err)
	}
	query := "retail daily limit send"
	vecs, err := f.Embed(ctx, []string{query})
	if err != nil {
		t.Fatal(err)
	}
	// Another workspace holds many vectors identical to the query, so they are
	// all nearer than any section of this workspace.
	other := "ret-other-" + uuid.NewString()[:8]
	if err := r.admin.CreateWorkspace(ctx, postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	literal := "[" + strings.Trim(strings.Join(strings.Fields(fmt.Sprint(vecs[0])), ","), "[]") + "]"
	if err := r.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		for i := range 120 {
			sum := sha256.Sum256(fmt.Appendf(nil, "other-%d", i))
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
				VALUES ($1,$2,$3,$4,$5,'p',$6::vector)`, other, hex.EncodeToString(sum[:]), f.spec.Model, f.spec.Version, f.spec.Dim, literal); err != nil {
				return err
			}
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
// the real[] cache, as a vector cached before migration 028 was, so the HNSW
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
