package model

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A completion of up to 8000 output tokens can take well over 30 seconds.
// The default client allows two minutes, and the caller's deadline (the
// attempt's remaining wall budget) still ends a call sooner.
func TestDefaultTimeoutFitsALongCompletionAndHonoursTheDeadline(t *testing.T) {
	if got := (&OpenAI{}).httpClient().Timeout; got < 2*time.Minute {
		t.Fatalf("default model timeout = %s", got)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := (&OpenAI{BaseURL: srv.URL, APIKey: "test-key", Model: "fake-model"}).Complete(ctx, Request{System: "s", User: "u", MaxTokens: 10})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 10*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(started))
	}
}
