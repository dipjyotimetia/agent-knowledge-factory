package slack_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/slack"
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
		_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{Location: "slack://C1/1700000000.000100", Version: "1700000000.000100"})
		if !errors.Is(err, ingestion.ErrUnauthorized) || errors.Is(err, ingestion.ErrNotFound) {
			t.Errorf("%s fetch: %v", code, err)
		}
		state, err := conn.Permissions(t.Context(), ingestion.SourceRef{})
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
	_, err := testSlack(t, srv, nil).Fetch(t.Context(), ingestion.ImmutableSourceRef{Location: "slack://C1/1700000000.000100", Version: "1700000000.000100"})
	if !errors.Is(err, ingestion.ErrNotFound) {
		t.Fatalf("fetch: %v", err)
	}
}

// In pinned mode, one configured message that is gone becomes a delete for
// that message, and the other configured messages are still listed. It used
// to fail the whole page on every later sync and never withdraw the message.
func TestPinnedMissingMessageIsADelete(t *testing.T) {
	const kept, gone = "1700000001.000100", "1700000002.000100"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/conversations.history") && r.URL.Query().Get("latest") == kept {
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","text":"kept","ts":"` + kept + `"}]}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/conversations.history") {
			_, _ = w.Write([]byte(`{"ok":true,"messages":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":false,"error":"thread_not_found"}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	conn, err := slack.NewConnector(slack.ConnectorConfig{
		SourceID: "chat", BaseURL: srv.URL, Token: "token", Hosts: []string{host},
		Channel: "C1", Messages: []string{gone, kept}, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := conn.Discover(t.Context(), ingestion.Scope{}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]ingestion.ChangeKind{}
	for _, ch := range page.Changes {
		if ch.Version == "" {
			t.Fatalf("change without a version: %+v", ch)
		}
		kinds[ch.Location] = ch.Kind
	}
	if kinds["slack://C1/"+gone] != ingestion.ChangeDelete || kinds["slack://C1/"+kept] != ingestion.ChangeUpsert {
		t.Fatalf("changes = %+v", page.Changes)
	}
}
