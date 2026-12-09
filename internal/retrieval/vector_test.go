package retrieval_test

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/jackc/pgx/v5"
)

// concepts groups words that mean the same thing. The fake embedder maps every
// word of a group to one dimension, which is what a real model does for
// synonyms. It is a test double with a fixed vocabulary, not a model.
var concepts = [][]string{
	{"limit", "limits", "daily", "day", "ceiling", "cap"},
	{"pay", "payment", "payments", "transfer", "send"},
	{"retail", "customer", "consumer"},
	{"throttled", "429", "rate", "throttle", "backoff", "retry", "wait"},
	{"outbox", "published", "rows", "retention", "keep", "kept", "delete", "deleted"},
	{"refund", "refunded", "settlement", "reverse"},
	{"dormant", "inactive", "activity", "idle"},
	{"event", "events", "movement", "lifecycle", "topic"},
}

type fakeEmbedder struct {
	mu      sync.Mutex
	spec    index.EmbeddingSpec
	calls   int
	texts   []string
	failing bool
	badDim  bool
}

func newFake() *fakeEmbedder {
	return &fakeEmbedder{spec: index.EmbeddingSpec{Model: "fake-concepts", Version: "v1", Dim: len(concepts)}}
}

func (f *fakeEmbedder) Spec() index.EmbeddingSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spec
}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failing {
		return nil, errors.New("provider says: secret-token-abc is invalid")
	}
	f.texts = append(f.texts, texts...)
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, f.spec.Dim)
		for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) {
			for d, group := range concepts {
				for _, g := range group {
					if g == w && d < len(vec) {
						vec[d]++
					}
				}
			}
		}
		var norm float64
		for _, v := range vec {
			norm += float64(v) * float64(v)
		}
		if norm > 0 {
			for j := range vec {
				vec[j] = float32(float64(vec[j]) / math.Sqrt(norm))
			}
		}
		if f.badDim {
			vec = vec[:len(vec)-1]
		}
		out[i] = vec
	}
	return out, nil
}

func (f *fakeEmbedder) sent() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.texts, "\n")
}

func vectorEngine(f *fakeEmbedder, policy string, strict bool) retrieval.Engine {
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeVector
	cfg.VectorDataPolicy = policy
	cfg.VectorStrict = strict
	var embedder retrieval.Embedder
	if f != nil {
		embedder = f
	}
	return retrieval.Engine{Config: cfg, Embedder: embedder}
}

func vectorTree() map[string]string {
	return map[string]string{
		"limits.md":  page("Payment ceilings", owned, "# Ceilings\n\nA retail customer may send 10,000 AUD each day.\n"),
		"rate.md":    page("API rate limits", owned, "# Backoff\n\nAfter a 429 response wait for the Retry-After header.\n"),
		"outbox.md":  page("Outbox", owned, "# Retention\n\nPublished rows are deleted after 14 days.\n"),
		"dormant.md": page("Account states", owned, "# Dormancy\n\nAn account with no activity for a year is dormant.\n"),
		"secrets.md": page("Credentials", owned, "# Keys\n\nThe deployment key is AKIAIOSFODNN7EXAMPLE and must be rotated.\n"),
	}
}

// 34-E: with a provider configured, an approved data policy and cached
// embeddings, fusion recalls a paraphrase that no word of the query matches, and
// the response says the vector path was active.
func Test34EVectorFusionRecallsAParaphraseAndLabelsItself(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	f := newFake()
	e := vectorEngine(f, "workspace-shareable-v1", false)
	ctx := t.Context()
	query := "ceiling for consumer transfers per day"
	lexical, err := r.engine(retrieval.ModeSections).Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil || contains(uris(lexical.Results), "kb://t/limits") {
		t.Fatalf("the paraphrase was already matched lexically: %+v %v", lexical.Results, err)
	}
	stored, withheld, err := e.EmbedPending(ctx, src, 100)
	if err != nil || stored == 0 || withheld != 1 {
		t.Fatalf("embed: stored=%d withheld=%d %v", stored, withheld, err)
	}
	res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	// One section was withheld from the provider because it looks like a secret,
	// so the index is incomplete and the response says so.
	if res.Mode != "vector" || len(res.Results) == 0 || res.Results[0].URI != "kb://t/limits" || join(res.Warnings) != "vector-index-incomplete" {
		t.Fatalf("vector search: mode=%s warnings=%v results=%+v", res.Mode, res.Warnings, res.Results)
	}
	// Deterministic: the same query gives the same fused order.
	again, err := e.Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil || join(uris(again.Results)) != join(uris(res.Results)) {
		t.Fatalf("fusion is not deterministic: %v vs %v", uris(again.Results), uris(res.Results))
	}
	b, err := e.Context(ctx, src, retrieval.ContextRequest{Query: query})
	if err != nil || b.Mode != "vector" || len(b.Items) == 0 || b.Items[0].URI != "kb://t/limits" {
		t.Fatalf("vector context: %+v %v", b, err)
	}
	// Nothing that looks like a secret was sent to the provider.
	if strings.Contains(f.sent(), "AKIA") {
		t.Fatalf("a secret-bearing section was sent to the provider")
	}
	// A section that is in both pools ranks above one in a single pool.
	both, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "retail daily limit send"})
	if err != nil || len(both.Results) == 0 || both.Results[0].URI != "kb://t/limits" {
		t.Fatalf("a section in both pools did not lead: %+v %v", both.Results, err)
	}
}

// 34-E: every way the vector path can be unavailable has one documented
// outcome. By default the query is answered by section ranking, the response
// says so and its mode is never "vector". In strict mode it is an error.
func Test34EVectorUnavailableFallsBackOrFailsStrictly(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	ctx := t.Context()
	ready := newFake()
	if _, _, err := vectorEngine(ready, "policy-v1", false).EmbedPending(ctx, src, 100); err != nil {
		t.Fatal(err)
	}
	failing, dim := newFake(), newFake()
	failing.failing, dim.badDim = true, true
	otherModel := newFake()
	otherModel.spec.Version = "v2"
	for name, tc := range map[string]struct {
		engine retrieval.Engine
		query  string
		reason string
	}{
		"no embedder":      {vectorEngine(nil, "policy-v1", false), "retail daily limit", "not-configured"},
		"not approved":     {vectorEngine(ready, "", false), "retail daily limit", "not-approved"},
		"provider failure": {vectorEngine(failing, "policy-v1", false), "retail daily limit", "provider-error"},
		"wrong dimension":  {vectorEngine(dim, "policy-v1", false), "retail daily limit", "misconfigured"},
		"nothing embedded": {vectorEngine(otherModel, "policy-v1", false), "retail daily limit", "no-embeddings"},
	} {
		res, err := tc.engine.Search(ctx, src, retrieval.SearchRequest{Query: tc.query})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Mode != "sections" || !contains(res.Warnings, "vector-unavailable:"+tc.reason) {
			t.Fatalf("%s: mode=%s warnings=%v", name, res.Mode, res.Warnings)
		}
		strict := tc.engine
		strict.Config.VectorStrict = true
		_, err = strict.Search(ctx, src, retrieval.SearchRequest{Query: tc.query})
		var ve *retrieval.VectorError
		if !errors.Is(err, retrieval.ErrVectorUnavailable) || !errors.As(err, &ve) || ve.Reason != tc.reason {
			t.Fatalf("%s strict: %v", name, err)
		}
		if strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("%s: provider output reached the error: %v", name, err)
		}
		if f, ok := retrieval.Classify(err); !ok || f.Status != 503 || f.Code != "vector_unavailable" {
			t.Fatalf("%s: classified as %+v", name, f)
		}
		b, err := tc.engine.Context(ctx, src, retrieval.ContextRequest{Query: tc.query})
		if err != nil || b.Mode != "sections" {
			t.Fatalf("%s: context mode %s %v", name, b.Mode, err)
		}
	}
	// A query that holds a secret is not executed in any mode and is never sent
	// to the provider.
	before := ready.calls
	res, err := vectorEngine(ready, "policy-v1", false).Search(ctx, src, retrieval.SearchRequest{Query: "AKIAIOSFODNN7EXAMPLE rotation"})
	if err != nil || len(res.Results) != 0 || !contains(res.Warnings, "query-withheld") || ready.calls != before || strings.Contains(ready.sent(), "rotation") {
		t.Fatalf("a secret-bearing query: %+v calls %d->%d %v", res, before, ready.calls, err)
	}
	// A query that holds personal data is answered lexically but never sent to
	// the provider, since the query log redacts it.
	before = ready.calls
	res, err = vectorEngine(ready, "policy-v1", false).Search(ctx, src, retrieval.SearchRequest{Query: "rotation for jane.doe@example.com"})
	if err != nil || !contains(res.Warnings, "vector-unavailable:query-withheld") || ready.calls != before || strings.Contains(ready.sent(), "jane.doe") {
		t.Fatalf("a PII-bearing query: %+v calls %d->%d %v", res, before, ready.calls, err)
	}
	strictPII := vectorEngine(ready, "policy-v1", true)
	var ve *retrieval.VectorError
	if _, err := strictPII.Search(ctx, src, retrieval.SearchRequest{Query: "rotation for jane.doe@example.com"}); !errors.As(err, &ve) || ve.Reason != "query-withheld" || ready.calls != before {
		t.Fatalf("a PII-bearing query in strict mode: %v calls %d->%d", err, before, ready.calls)
	}
	// A provider that fails while embedding the corpus changes nothing.
	failing.spec.Version = "v9"
	if _, _, err := vectorEngine(failing, "policy-v1", false).EmbedPending(ctx, src, 100); !errors.Is(err, retrieval.ErrVectorUnavailable) {
		t.Fatalf("embed with a failing provider: %v", err)
	}
	if _, _, err := vectorEngine(ready, "", false).EmbedPending(ctx, src, 100); !errors.Is(err, retrieval.ErrNotApproved) {
		t.Fatalf("embed without an approved data policy: %v", err)
	}
	if ready.calls == 0 || failing.calls == 0 {
		t.Fatal("the fakes were never called")
	}
}

// 34-E: the embedding cache is content-addressed and versioned. A new model
// version reads none of the old vectors, a changed section needs a new one and
// the old rows are not served for the new text.
func Test34EEmbeddingCacheInvalidatesByVersionAndContent(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	ctx := t.Context()
	v1 := newFake()
	e1 := vectorEngine(v1, "policy-v1", false)
	first, _, err := e1.EmbedPending(ctx, src, 100)
	if err != nil || first == 0 {
		t.Fatalf("first embed %d %v", first, err)
	}
	if again, _, err := e1.EmbedPending(ctx, src, 100); err != nil || again != 0 {
		t.Fatalf("a second pass re-embedded %d sections: %v", again, err)
	}
	rows := r.count(`SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1 AND model='fake-concepts' AND model_version='v1' AND data_policy='policy-v1'`, r.ws)
	if rows != first {
		t.Fatalf("rows %d, stored %d", rows, first)
	}
	v2 := newFake()
	v2.spec.Version = "v2"
	e2 := vectorEngine(v2, "policy-v1", false)
	res, err := e2.Search(ctx, src, retrieval.SearchRequest{Query: "retail daily limit"})
	if err != nil || res.Mode != "sections" || !contains(res.Warnings, "vector-unavailable:no-embeddings") {
		t.Fatalf("a new model version read the old vectors: %+v %v", res, err)
	}
	if n, _, err := e2.EmbedPending(ctx, src, 100); err != nil || n != first {
		t.Fatalf("v2 embedded %d, want %d: %v", n, first, err)
	}
	if res, err := e2.Search(ctx, src, retrieval.SearchRequest{Query: "ceiling consumer transfers day"}); err != nil || res.Mode != "vector" {
		t.Fatalf("v2 search: %+v %v", res, err)
	}
	// Changing one section's text makes exactly that section pending again.
	changed := vectorTree()
	changed["limits.md"] = page("Payment ceilings", owned, "# Ceilings\n\nA retail customer may send 20,000 AUD each day.\n")
	r.install(changed)
	n, _, err := e2.EmbedPending(ctx, retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws), 100)
	if err != nil || n != 1 {
		t.Fatalf("a changed section embedded %d: %v", n, err)
	}
	// A dimension change is a new space and is refused when mixed.
	bad := newFake()
	bad.badDim = true
	bad.spec.Version = "v3"
	if _, _, err := vectorEngine(bad, "policy-v1", false).EmbedPending(ctx, src, 100); err == nil {
		t.Fatal("vectors of the wrong dimension were stored")
	}
}

// 34-E: only served text is ever embedded and only served text is ever
// retrieved by vector. A withdrawn item is neither offered to the provider nor
// returned, even though its vectors were cached while it was served.
func Test34EVectorPathHonoursWithdrawalBeforeFusion(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	ctx := t.Context()
	f := newFake()
	e := vectorEngine(f, "policy-v1", false)
	if _, _, err := e.EmbedPending(ctx, src, 100); err != nil {
		t.Fatal(err)
	}
	res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "ceiling consumer transfers day"})
	if err != nil || len(res.Results) == 0 || res.Results[0].URI != "kb://t/limits" {
		t.Fatalf("before withdrawal: %+v %v", res.Results, err)
	}
	r.withdraw("kb://t/limits")
	res, err = e.Search(ctx, src, retrieval.SearchRequest{Query: "ceiling consumer transfers day"})
	if err != nil || contains(uris(res.Results), "kb://t/limits") {
		t.Fatalf("a withdrawn item was returned by the vector path: %+v %v", res.Results, err)
	}
	b, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "ceiling consumer transfers day"})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range b.Items {
		if it.URI == "kb://t/limits" {
			t.Fatalf("a withdrawn item entered vector context")
		}
	}
	// A fresh model version embeds the corpus: the withdrawn text is not sent.
	next := newFake()
	next.spec.Version = "v2"
	if _, _, err := vectorEngine(next, "policy-v1", false).EmbedPending(ctx, src, 100); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(next.sent(), "10,000 AUD") {
		t.Fatal("the text of a withdrawn item was sent to the provider")
	}
}

// 34-E: the baseline migration is the one script that creates pgvector, and
// a migrated database has the extension.
func Test34EOnlyPgvectorMigrationCreatesTheExtension(t *testing.T) {
	create := regexp.MustCompile(`(?i)create\s+extension[^;]*vector`)
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	var creators []string
	for _, entry := range entries {
		raw, err := fs.ReadFile(migrations.Files, entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		var code []string
		for line := range strings.SplitSeq(string(raw), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				code = append(code, line)
			}
		}
		if create.MatchString(strings.Join(code, "\n")) {
			creators = append(creators, entry.Name())
		}
	}
	if len(creators) != 1 || creators[0] != "001_foundation.sql" {
		t.Fatalf("vector extension created by %v", creators)
	}
	r := newRig(t)
	if n := r.count(`SELECT count(*) FROM pg_extension WHERE extname='vector'`); n != 1 {
		t.Fatalf("pgvector extension count %d", n)
	}
}

// 34-E: embeddings are workspace scoped under row-level security, and the
// runtime role can fill and prune the cache but cannot rewrite a vector.
func Test34EEmbeddingCacheIsWorkspaceScopedAndAppendOnly(t *testing.T) {
	a, b := newRig(t), newRig(t)
	a.install(vectorTree())
	b.install(vectorTree())
	ctx := t.Context()
	if _, _, err := vectorEngine(newFake(), "policy-v1", false).EmbedPending(ctx, retrieval.PublishedSource(a.reader(retrieval.DefaultConfig()), a.ws), 100); err != nil {
		t.Fatal(err)
	}
	if n := a.count(`SELECT count(*) FROM knowledge_embeddings`); n == 0 {
		t.Fatal("nothing cached")
	}
	if n := b.count(`SELECT count(*) FROM knowledge_embeddings`); n != 0 {
		t.Fatalf("workspace B sees %d vectors of workspace A", n)
	}
	if n := a.count(`SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`, b.ws); n != 0 {
		t.Fatalf("workspace A reads rows labelled with B")
	}
	if err := a.app.WithWorkspace(ctx, a.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_embeddings SET embedding = embedding`)
		return err
	}); err == nil {
		t.Fatal("the runtime role rewrote a vector")
	}
}

// 34-D: the benchmark compares the optional vector path with the other modes.
// The embedder is the fixed-vocabulary test double, so the numbers describe the
// fusion mechanics and say nothing about any real model.
func Test34DBenchmarkIncludesTheTestOnlyVectorMode(t *testing.T) {
	b, corpus := benchDataset(t)
	r, _, _ := benchRig(t, b, corpus)
	cfg := retrieval.DefaultConfig()
	svc := r.reader(cfg)
	src := retrieval.PublishedSource(svc, r.ws)
	f := newFake()
	e := vectorEngine(f, "bench-policy", false)
	if _, _, err := e.EmbedPending(t.Context(), src, 1000); err != nil {
		t.Fatal(err)
	}
	vec, err := evaluations.RunBenchmark(t.Context(), b, "vector (test double)", retriever(e, src, b.K, bodyOf(t, svc, r.ws)))
	if err != nil {
		t.Fatal(err)
	}
	sections := runMode(t, r, b, retrieval.ModeSections)
	t.Logf("%-22s all: R@5 %.3f MRR %.3f FP %d/%d forbidden %d | heldout R@5 %.3f MRR %.3f", vec.Mode, vec.All.Recall, vec.All.MRR,
		vec.All.NoAnswerFalsePositives, vec.All.NoAnswer, vec.All.ForbiddenExposures, vec.Heldout.Recall, vec.Heldout.MRR)
	t.Logf("%-22s all: R@5 %.3f MRR %.3f FP %d/%d forbidden %d | heldout R@5 %.3f MRR %.3f", "sections", sections.All.Recall, sections.All.MRR,
		sections.All.NoAnswerFalsePositives, sections.All.NoAnswer, sections.All.ForbiddenExposures, sections.Heldout.Recall, sections.Heldout.MRR)
	if vec.All.ForbiddenExposures != 0 {
		t.Fatalf("the vector path exposed forbidden items")
	}
}

// A withheld section stays pending. Paging by digest cursor reaches every
// storable section behind it and ends, instead of re-reading the same page.
func TestEmbedPendingAfterPagesPastWithheldSections(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	e := vectorEngine(newFake(), "policy-v1", false)
	ctx := t.Context()
	stored, withheld, after := 0, 0, ""
	for range 20 {
		got, err := e.EmbedPendingAfter(ctx, src, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got.Last == "" {
			break
		}
		stored, withheld, after = stored+got.Stored, withheld+got.Withheld, got.Last
	}
	if stored != 4 || withheld != 1 {
		t.Fatalf("stored=%d withheld=%d, want 4 and 1", stored, withheld)
	}
	if got, err := e.EmbedPendingAfter(ctx, src, after, 1); err != nil || got.Last != "" {
		t.Fatalf("queue did not end: %q %v", got.Last, err)
	}
}

// The exact scan keeps the sections nearest the query when the scan cap cuts
// the pool, not the first ones by URI.
func TestExactVectorScanOrdersByDistance(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	f := newFake()
	e := vectorEngine(f, "policy-v1", false)
	ctx := t.Context()
	if _, _, err := e.EmbedPending(ctx, src, 100); err != nil {
		t.Fatal(err)
	}
	q, err := f.Embed(ctx, []string{"ceiling for consumer transfers per day"})
	if err != nil {
		t.Fatal(err)
	}
	spec := f.Spec()
	spec.DataPolicy = "policy-v1"
	pool, err := src.Vectors(ctx, index.SectionQuery{Pool: 10, QueryVector: q[0]}, spec, 1, "")
	if err != nil || len(pool.Hits) != 1 || pool.Hits[0].URI != "kb://t/limits" {
		t.Fatalf("%+v %v", pool.Hits, err)
	}
}
