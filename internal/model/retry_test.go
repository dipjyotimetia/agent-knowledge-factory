package model_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
)

// A rate limit carries the provider's Retry-After, capped, and a 200 the
// adapter cannot read is an outage the curator retries, not a refusal.
func TestOpenAIRetryAfterAndMalformedReplies(t *testing.T) {
	var reply func(http.ResponseWriter)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reply(w) }))
	t.Cleanup(srv.Close)
	provider := &model.OpenAI{BaseURL: srv.URL, APIKey: "test-key", Model: "fake-model", HTTP: srv.Client()}
	call := func() error {
		_, err := provider.Complete(t.Context(), model.Request{System: "s", User: "u", MaxTokens: 10})
		return err
	}
	for header, want := range map[string]time.Duration{"45": 45 * time.Second, "": 0, "soon": 0, "-3": 0, "99999": 10 * time.Minute, "9223372036854775807": 10 * time.Minute} {
		reply = func(w http.ResponseWriter) {
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}
		var status *model.StatusError
		if err := call(); !errors.As(err, &status) || status.Status != 429 || status.RetryDelay() != want {
			t.Fatalf("Retry-After %q: %v %+v", header, err, status)
		}
	}
	for _, body := range []string{`{"choices":`, `{"choices":[]}`} {
		reply = func(w http.ResponseWriter) { _, _ = w.Write([]byte(body)) }
		if err := call(); !errors.Is(err, curator.ErrUnavailable) {
			t.Fatalf("body %q: %v", body, err)
		}
	}
}
