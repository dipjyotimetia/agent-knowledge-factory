package model_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestOpenAIAdapterParsesUsage(t *testing.T) {
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":11,"completion_tokens":4}}`))
	}))
	t.Cleanup(srv.Close)
	provider := &model.OpenAI{BaseURL: srv.URL, APIKey: "test-key", Model: "fake-model", HTTP: srv.Client()}
	got, err := provider.Complete(context.Background(), model.Request{System: "s", User: "dedupe", MaxTokens: 200})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "hello" || got.InputTokens != 11 || got.OutputTokens != 4 {
		t.Fatalf("response = %+v", got)
	}
	if sawAuth != "Bearer test-key" {
		t.Fatalf("auth = %s", sawAuth)
	}
}

func TestOpenAIRecordsTokenUsageMetric(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":11,"completion_tokens":4}}`))
	}))
	t.Cleanup(srv.Close)
	provider := &model.OpenAI{BaseURL: srv.URL, APIKey: "test-key", Model: "fake-model", HTTP: srv.Client()}
	if _, err := provider.Complete(context.Background(), model.Request{System: "s", User: "u"}); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	sums := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "gen_ai.client.token.usage" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Histogram[int64]).DataPoints {
				kind, _ := dp.Attributes.Value("gen_ai.token.type")
				if got, _ := dp.Attributes.Value("gen_ai.request.model"); got.AsString() != "fake-model" {
					t.Fatalf("model attribute = %v", got)
				}
				sums[kind.AsString()] = dp.Sum
			}
		}
	}
	if sums["input"] != 11 || sums["output"] != 4 {
		t.Fatalf("usage = %v", sums)
	}
}
