package retrieval

import (
	"context"
	"errors"
	"slices"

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
// vectorTrace receives the vector pool of a traced rank: the sections kept
// for fusion and those cut by VectorMinCosine.
type vectorTrace struct {
	kept, cut []section
}

func (e Engine) fuse(ctx context.Context, src Source, sq index.SectionQuery, query, session string, release index.ReleaseInfo, lexical []section, trace *vectorTrace) ([]section, []string, error) {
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
	// A query that holds a secret-like value or personal data is not sent to
	// a provider. The query log redacts both, so the provider sees no more.
	if policy.Redact(query) != query || policy.RedactPII(query) != query {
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
		// The cosine was computed in SQL, in float64, from the cached vector
		// of a section that already passed the visibility statement.
		cos := h.Cosine
		if cos < cfg.VectorMinCosine {
			if trace != nil {
				trace.cut = append(trace.cut, section{hit: h.SectionHit, vec: cos})
			}
			continue
		}
		vector = append(vector, section{hit: h.SectionHit, score: round6(cos), vec: cos})
	}
	slices.SortStableFunc(vector, compareSections)
	if len(vector) > cfg.Pool {
		vector = vector[:cfg.Pool]
	}
	if trace != nil {
		trace.kept = vector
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
	slices.SortStableFunc(out, compareSections)
	return out, warnings, nil
}

// EmbedPending caches vectors for served sections that have none for the
// provider's current spec, up to limit. It reads only text the source serves
// today, skips any section that looks like it holds a secret, and refuses to
// run without an approved data policy. It returns how many vectors were stored
// and how many sections were withheld.
func (e Engine) EmbedPending(ctx context.Context, src Source, limit int) (stored, withheld int, err error) {
	got, err := e.EmbedPendingAfter(ctx, src, "", limit)
	return got.Stored, got.Withheld, err
}

// EmbedProgress is one EmbedPendingAfter page: vectors stored, sections
// withheld as secret-like, and the digest of the last section read ("" when
// there was none).
type EmbedProgress struct {
	Stored   int
	Withheld int
	Last     string
}

// EmbedPendingAfter is EmbedPending over the sections whose digest sorts after
// the cursor. It returns the digest of the last section it read, or "" when
// there was none, so a caller can page past withheld sections, which stay
// pending, instead of reading the same page forever.
func (e Engine) EmbedPendingAfter(ctx context.Context, src Source, after string, limit int) (EmbedProgress, error) {
	var out EmbedProgress
	spec, reason := e.spec()
	switch reason {
	case "":
	case reasonNotApproved:
		return out, ErrNotApproved
	default:
		return out, &VectorError{Reason: reason}
	}
	pending, err := src.Pending(ctx, spec, after, limit)
	if err != nil {
		return out, err
	}
	if len(pending) > 0 {
		out.Last = pending[len(pending)-1].Digest
	}
	var texts []string
	var digests []string
	for _, p := range pending {
		if policy.Redact(p.Text) != p.Text {
			out.Withheld++
			continue
		}
		texts = append(texts, p.Text)
		digests = append(digests, p.Digest)
	}
	if len(texts) == 0 {
		return out, nil
	}
	vecs, err := e.Embedder.Embed(ctx, texts)
	if cerr := ctx.Err(); cerr != nil {
		return out, cerr
	}
	if err != nil {
		return out, &VectorError{Reason: reasonProvider}
	}
	if len(vecs) != len(texts) {
		return out, &VectorError{Reason: reasonMisconfigured}
	}
	rows := make([]index.EmbeddingRow, len(vecs))
	for i, v := range vecs {
		if len(v) != spec.Dim {
			return out, &VectorError{Reason: reasonMisconfigured}
		}
		rows[i] = index.EmbeddingRow{Digest: digests[i], Vector: v}
	}
	if err := src.Store(ctx, spec, rows); err != nil {
		return out, err
	}
	out.Stored = len(rows)
	return out, nil
}
