package embeddings

import (
	"context"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// instrumented counts and times provider calls. Labels are the provider name
// and the result only: no text, model output or error detail is recorded.
type instrumented struct {
	inner    retrieval.Embedder
	provider string
}

func instrument(inner retrieval.Embedder, provider string) retrieval.Embedder {
	if inner == nil {
		return nil
	}
	return instrumented{inner: inner, provider: provider}
}

func (i instrumented) Spec() index.EmbeddingSpec { return i.inner.Spec() }

func (i instrumented) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	start := time.Now()
	out, err := i.inner.Embed(ctx, texts)
	telemetry.EmbeddingRequestSeconds.Observe(time.Since(start).Seconds(), i.provider)
	telemetry.EmbeddingTexts.Add(uint64(len(texts)), i.provider)
	result := "ok"
	if err != nil {
		result = "error"
	}
	telemetry.EmbeddingRequests.Inc(i.provider, result)
	return out, err
}
