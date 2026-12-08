package slack_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// A channel the app can no longer read is not a message that vanished: the
// fetch stops the source (ErrUnauthorized) instead of being skipped while the
// cursor moves past it. Permissions still reads it as a confirmed denial.
func TestChannelOutOfReachIsNotVanished(t *testing.T) {
	for _, code := range []string{"not_in_channel", "channel_not_found", "is_archived"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ok":false,"error":"` + code + `"}`))
		}))
		conn := testSlack(t, srv, nil)
		_, err := conn.Fetch(context.Background(), ingestion.ImmutableSourceRef{Location: "slack://C1/1700000000.000100", Version: "1700000000.000100"})
		if !errors.Is(err, ingestion.ErrUnauthorized) || errors.Is(err, ingestion.ErrNotFound) {
			t.Errorf("%s fetch: %v", code, err)
		}
		state, err := conn.Permissions(context.Background(), ingestion.SourceRef{})
		if err != nil || state.Status != ingestion.PermissionDenied {
			t.Errorf("%s permissions: %+v %v", code, state, err)
		}
		srv.Close()
	}
}

// A deleted message falls through to conversations.replies, which answers
// thread_not_found. That is this object gone, not a provider outage that
// would abort every page holding it.
func TestDeletedMessageIsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/conversations.history") {
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","text":"older","ts":"1699999999.000100"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":false,"error":"thread_not_found"}`))
	}))
	defer srv.Close()
	_, err := testSlack(t, srv, nil).Fetch(context.Background(), ingestion.ImmutableSourceRef{Location: "slack://C1/1700000000.000100", Version: "1700000000.000100"})
	if !errors.Is(err, ingestion.ErrNotFound) {
		t.Fatalf("fetch: %v", err)
	}
}
