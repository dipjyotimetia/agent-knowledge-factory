package retrieval

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Embedder turns text into vectors. It is the only thing that may call a
// provider, and only an operator wires one in: no binary in this repository
// ships a provider, a network call or a model. A fake with a fixed vocabulary
// serves the tests.
type Embedder interface {
	// Spec names the embedding space: model, version and dimension. A change
	// of any of them invalidates every cached vector of the previous spec.
	Spec() index.EmbeddingSpec
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// Unavailable reasons. They are stable codes. Provider output is never put in
// a warning or an error.
const (
	reasonNotConfigured = "not-configured"
	reasonNotApproved   = "not-approved"
	reasonMisconfigured = "misconfigured"
	reasonQueryWithheld = "query-withheld"
	reasonProvider      = "provider-error"
	reasonNoEmbeddings  = "no-embeddings"
)

// ErrNotApproved is returned when embedding is attempted without an approved
// data policy.
var ErrNotApproved = errors.New("embedding data policy is not approved")

func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func (e Engine) spec() (index.EmbeddingSpec, string) {
	cfg := e.config()
	if e.Embedder == nil {
		return index.EmbeddingSpec{}, reasonNotConfigured
	}
	if cfg.VectorDataPolicy == "" {
		return index.EmbeddingSpec{}, reasonNotApproved
	}
	spec := e.Embedder.Spec()
	spec.DataPolicy = cfg.VectorDataPolicy
	if !spec.Valid() {
		return index.EmbeddingSpec{}, reasonMisconfigured
	}
	return spec, ""
}

// fuse adds the vector pool to the lexical ranking by reciprocal rank fusion.
// Both pools were read through the same visibility statement before any rank
// was assigned, so fusion can only reorder what was already visible. When the
// vector path cannot answer, fuse returns a nil ranking and a warning, and the
// caller reports the section mode it actually used. In strict mode it returns
// an error instead. release is the release the lexical pool was read from: a
// vector pool read from any other release is refused, so one answer never
// mixes sections of two releases.
func (e Engine) fuse(ctx context.Context, src Source, sq index.SectionQuery, query, session string, release index.ReleaseInfo, lexical []section) ([]section, []string, error) {
	cfg := e.config()
	unavailable := func(reason string) ([]section, []string, error) {
		if cfg.VectorStrict {
			return nil, nil, &VectorError{Reason: reason}
		}
		return nil, []string{"vector-unavailable:" + reason}, nil
	}
	spec, reason := e.spec()
	if reason != "" {
		return unavailable(reason)
	}
	// A query that holds a secret-like value is not sent to a provider.
	if policy.Redact(query) != query {
		return unavailable(reasonQueryWithheld)
	}
	vecs, err := e.Embedder.Embed(ctx, []string{query})
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err != nil {
		return unavailable(reasonProvider)
	}
	if len(vecs) != 1 || len(vecs[0]) != spec.Dim {
		return unavailable(reasonMisconfigured)
	}
	sq.QueryVector = vecs[0]
	vp, err := src.Vectors(ctx, sq, spec, cfg.VectorScanCap, session)
	if err != nil {
		return nil, nil, err
	}
	if vp.Release.SHA != release.SHA || vp.Release.ID != release.ID {
		return nil, nil, index.ErrRevisionChanged
	}
	if len(vp.Hits) == 0 {
		return unavailable(reasonNoEmbeddings)
	}
	var warnings []string
	if vp.Embedded < vp.Visible {
		warnings = append(warnings, "vector-index-incomplete")
	}
	if vp.Capped {
		warnings = append(warnings, "vector-scan-capped")
	}
	type key struct {
		uri     string
		ordinal int
	}
	vector := make([]section, 0, len(vp.Hits))
	for _, h := range vp.Hits {
		cos := cosine(vecs[0], h.Vector)
		if cos < cfg.VectorMinCosine {
			continue
		}
		vector = append(vector, section{hit: h.SectionHit, score: round6(cos), vec: cos})
	}
	sort.SliceStable(vector, func(i, j int) bool { return less(vector[i], vector[j]) })
	if len(vector) > cfg.Pool {
		vector = vector[:cfg.Pool]
	}
	fused := map[key]*section{}
	add := func(list []section) {
		for i, s := range list {
			k := key{s.hit.URI, s.hit.Ordinal}
			cur, ok := fused[k]
			if !ok {
				c := section{hit: s.hit}
				cur = &c
				fused[k] = cur
			}
			cur.score += 1 / float64(cfg.RRFK+i+1)
		}
	}
	add(lexical)
	add(vector)
	out := make([]section, 0, len(fused))
	for _, s := range fused {
		s.score = round6(s.score)
		out = append(out, *s)
	}
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out, warnings, nil
}

// EmbedPending caches vectors for served sections that have none for the
// provider's current spec, up to limit. It reads only text the source serves
// today, skips any section that looks like it holds a secret, and refuses to
// run without an approved data policy. It returns how many vectors were stored
// and how many sections were withheld.
func (e Engine) EmbedPending(ctx context.Context, src Source, limit int) (stored, withheld int, err error) {
	stored, withheld, _, err = e.EmbedPendingAfter(ctx, src, "", limit)
	return stored, withheld, err
}

// EmbedPendingAfter is EmbedPending over the sections whose digest sorts after
// the cursor. It returns the digest of the last section it read, or "" when
// there was none, so a caller can page past withheld sections, which stay
// pending, instead of reading the same page forever.
func (e Engine) EmbedPendingAfter(ctx context.Context, src Source, after string, limit int) (stored, withheld int, last string, err error) {
	spec, reason := e.spec()
	switch reason {
	case "":
	case reasonNotApproved:
		return 0, 0, "", ErrNotApproved
	default:
		return 0, 0, "", &VectorError{Reason: reason}
	}
	pending, err := src.Pending(ctx, spec, after, limit)
	if err != nil {
		return 0, 0, "", err
	}
	if len(pending) > 0 {
		last = pending[len(pending)-1].Digest
	}
	var texts []string
	var digests []string
	for _, p := range pending {
		if policy.Redact(p.Text) != p.Text {
			withheld++
			continue
		}
		texts = append(texts, p.Text)
		digests = append(digests, p.Digest)
	}
	if len(texts) == 0 {
		return 0, withheld, last, nil
	}
	vecs, err := e.Embedder.Embed(ctx, texts)
	if err != nil {
		return 0, withheld, last, &VectorError{Reason: reasonProvider}
	}
	if len(vecs) != len(texts) {
		return 0, withheld, last, &VectorError{Reason: reasonMisconfigured}
	}
	rows := make([]index.EmbeddingRow, len(vecs))
	for i, v := range vecs {
		if len(v) != spec.Dim {
			return 0, withheld, last, &VectorError{Reason: reasonMisconfigured}
		}
		rows[i] = index.EmbeddingRow{Digest: digests[i], Vector: v}
	}
	if err := src.Store(ctx, spec, rows); err != nil {
		return 0, withheld, last, err
	}
	return len(rows), withheld, last, nil
}
