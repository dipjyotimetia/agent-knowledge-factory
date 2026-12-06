package embeddings

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// A configured provider is counted and timed by provider name only.
func TestBuildInstrumentsProvider(t *testing.T) {
	engine, err := Build(config.Embeddings{Provider: "hash", Dimensions: 8, ModelVersion: "v1"}, retrieval.Config{}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	before := telemetry.EmbeddingRequests.Value("hash", "ok")
	texts := telemetry.EmbeddingTexts.Value("hash")
	if _, err := engine.Embedder.Embed(context.Background(), []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if telemetry.EmbeddingRequests.Value("hash", "ok") != before+1 || telemetry.EmbeddingTexts.Value("hash") != texts+2 {
		t.Fatal("embedding call not counted")
	}
	if engine.Embedder.Spec() != (Hashing{Dim: 8, Version: "v1"}).Spec() {
		t.Fatal("spec not passed through")
	}
	empty, err := Build(config.Embeddings{}, retrieval.Config{}, nil)
	if err != nil || empty.Embedder != nil {
		t.Fatalf("no provider must leave the embedder unset: %v", err)
	}
}
