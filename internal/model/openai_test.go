package model_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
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
