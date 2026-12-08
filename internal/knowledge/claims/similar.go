package claims

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Vectorizer embeds short claim statements. It is optional. A nil vectorizer
// means the similarity pass does not run, and a model is never asked to embed.
type Vectorizer interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// DefaultSimilarCosine is the cosine at which two different claims about one
// entity are treated as a paraphrase. The result is an escalation, not a
// correction: similarity is not authority.
const DefaultSimilarCosine = 0.92

// Similar returns escalated conflicts for claims about the same entity whose
// statements embed near each other but whose values differ, and which Detect
// does not already group (they do not share a predicate). Pairs Detect owns
// are left to Detect. A secret statement is not sent to the vectorizer.
func Similar(ctx context.Context, all []KnowledgeClaim, vec Vectorizer, threshold float64) []Conflict {
	if vec == nil || len(all) < 2 {
		return nil
	}
	if threshold <= 0 || threshold > 1 {
		threshold = DefaultSimilarCosine
	}
	if len(all) > 80 {
		all = all[:80]
	}
	texts := make([]string, len(all))
	for i, c := range all {
		texts[i] = c.Predicate + " " + c.Value
		if policy.Redact(texts[i]) != texts[i] {
			texts[i] = ""
		}
	}
	var send []string
	var idx []int
	for i, text := range texts {
		if text == "" {
			continue
		}
		idx = append(idx, i)
		send = append(send, text)
	}
	if len(send) < 2 {
		return nil
	}
	vecs, err := vec.Embed(ctx, send)
	if err != nil || len(vecs) != len(send) {
		return nil
	}
	placed := map[int][]float32{}
	for n, i := range idx {
		placed[i] = vecs[n]
	}
	var out []Conflict
	seen := map[string]bool{}
	for a := 0; a < len(all); a++ {
		for b := a + 1; b < len(all); b++ {
			if len(out) >= 16 {
				return out
			}
			ca, cb := all[a], all[b]
			if ca.Entity == "" || ca.Entity != cb.Entity || ca.Domain != cb.Domain {
				continue
			}
			// Same predicate is Detect's job, including equal values.
			if ca.IdentityKey() == cb.IdentityKey() {
				continue
			}
			va, vb := placed[a], placed[b]
			if cosine32(va, vb) < threshold {
				continue
			}
			ids := []string{ca.ID, cb.ID}
			slices.Sort(ids)
			sig := digest("similar", ca.Entity, strings.Join(ids, ","))
			if seen[sig] {
				continue
			}
			seen[sig] = true
			uris := []string{ca.URI, cb.URI}
			slices.Sort(uris)
			out = append(out, Conflict{
				Signature: sig, IdentityKey: digest("similar-id", ca.Entity, ca.Domain),
				Domain: ca.Domain, Entity: ca.Entity, Predicate: "similar", Scope: ca.Scope,
				ClaimIDs: ids, URIs: uris, Resolution: ResolutionEscalated, Reason: "embedding-similar",
			})
		}
	}
	slices.SortFunc(out, func(a, b Conflict) int { return cmp.Compare(a.Signature, b.Signature) })
	return out
}

func cosine32(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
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
