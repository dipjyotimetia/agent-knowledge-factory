package embeddings

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// HashDimensions is the dimension of the local hashing provider.
const HashDimensions = 64

// Hashing is a bag-of-tokens embedding that never leaves the process.
// It is the provider tests and air-gapped comparisons use. It is not a
// semantic model, and a held-out gain measured with it is not a reason to
// change the default search mode.
type Hashing struct {
	// Dim is the vector length. Zero means HashDimensions.
	Dim int
	// Version is the model version stored with the cache. A change makes every
	// section pending again. Zero means "v1".
	Version string
}

// Spec names the hashing space.
func (h Hashing) Spec() index.EmbeddingSpec {
	dim := h.Dim
	if dim <= 0 {
		dim = HashDimensions
	}
	version := h.Version
	if version == "" {
		version = "v1"
	}
	return index.EmbeddingSpec{Model: "hashing", Version: version, Dim: dim}
}

// Embed returns one vector per text. A text that matches a secret rule is
// refused, and nothing is hashed from it.
func (h Hashing) Embed(_ context.Context, texts []string) ([][]float32, error) {
	spec := h.Spec()
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if err := rejectSecret(text); err != nil {
			return nil, err
		}
		out[i] = hashVec(text, spec.Dim)
	}
	return out, nil
}

func hashVec(text string, dim int) []float32 {
	vec := make([]float32, dim)
	for _, token := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		sum := fnv.New32a()
		_, _ = sum.Write([]byte(token))
		vec[int(sum.Sum32())%dim]++
	}
	var norm float64
	for _, v := range vec {
		norm += float64(v) * float64(v)
	}
	if norm == 0 {
		return vec
	}
	scale := float32(1 / math.Sqrt(norm))
	for i := range vec {
		vec[i] *= scale
	}
	return vec
}

func rejectSecret(text string) error {
	if policy.Redact(text) != text {
		return ErrSecret
	}
	return nil
}
