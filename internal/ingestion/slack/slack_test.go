package slack_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/slack"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

func TestFetchPinsARecordedMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/conversations.history") {
			t.Errorf("path %s", r.URL.Path)
		}
		if !strings.Contains(r.URL.RawQuery, "channel=C1") {
			t.Errorf("query %s", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U1","text":"Use eventId in the header","ts":"1700000000.000100"}]}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
	msg := fetchPinned(t, srv.URL, host)
	if msg.Version != "1700000000.000100" || msg.ID != "chat" || msg.Location != "slack://C1/1700000000.000100" ||
		string(msg.Content) != "Use eventId in the header" || msg.Classification != "secondary" || msg.Digest != ingestion.DigestOf(msg.Content) {
		t.Fatalf("message = %+v", msg)
	}
}

func TestFetchPinnedUsesTheEditedVersionAndRawBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","user":"U1","text":"v2 text","ts":"1700000000.000100","edited":{"ts":"1700000500.000200"}}]}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
	msg := fetchPinned(t, srv.URL, host)
	if msg.Version != "1700000500.000200" || msg.Location != "slack://C1/1700000000.000100" || string(msg.Content) != "v2 text" {
		t.Fatalf("message = %+v", msg)
	}
}

// fetchPinned reads message 1700000000.000100 of channel C1 as a pinned
// source would.
func fetchPinned(t *testing.T, base, host string) akfsource.Pinned {
	t.Helper()
	conn, err := slack.NewConnector(slack.ConnectorConfig{SourceID: "chat", BaseURL: base, Token: "token", Hosts: []string{host}, Channel: "C1",
		Messages: []string{"1700000000.000100"}, AllowLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	if conn.PinnedRequests() != 1 {
		t.Fatalf("planned %d requests", conn.PinnedRequests())
	}
	got, err := conn.FetchPinned(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("pinned %d messages", len(got))
	}
	return got[0]
}

func TestDiscoverReadsPaginatedThreadReplies(t *testing.T) {
	var mu sync.Mutex
	var replies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/conversations.history"):
			if r.URL.Query().Get("latest") == "" && r.URL.Query().Get("oldest") != "1699999800.000000" {
				t.Errorf("history oldest = %q", r.URL.Query().Get("oldest"))
			}
			_, _ = w.Write([]byte(slackHistoryFixture))
		case strings.HasSuffix(r.URL.Path, "/conversations.replies"):
			mu.Lock()
			replies = append(replies, r.URL.RawQuery)
			mu.Unlock()
			if r.URL.Query().Get("oldest") != "" && r.URL.Query().Get("oldest") != "1699999800.000000" {
				t.Errorf("replies oldest = %q", r.URL.Query().Get("oldest"))
			}
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(slackRepliesPage1))
				return
			}
			_, _ = w.Write([]byte(slackRepliesPage2))
		default:
			t.Errorf("path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	conn := testSlack(t, srv, nil)
	page, err := conn.Discover(t.Context(), ingestion.Scope{}, "1700000100.000000;;", 2)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ingestion.Change{}
	for _, ch := range page.Changes {
		got[ch.Location] = ch
	}
	if len(got) != 4 {
		t.Fatalf("changes = %+v", page.Changes)
	}
	parent := got["slack://C1/1700000001.000100"]
	reply := got["slack://C1/1700000002.000100"]
	edited := got["slack://C1/1700000003.000100"]
	deleted := got["slack://C1/1700000004.000100"]
	if parent.Kind != ingestion.ChangeUpsert || parent.Version != "1700000001.000100" {
		t.Fatalf("parent = %+v", parent)
	}
	if reply.Kind != ingestion.ChangeUpsert || reply.Version != "1700000002.000100" {
		t.Fatalf("reply = %+v", reply)
	}
	if edited.Kind != ingestion.ChangeUpsert || edited.Version != "1700000009.000100" {
		t.Fatalf("edited reply = %+v", edited)
	}
	if deleted.Kind != ingestion.ChangeDelete || deleted.Detail != "deleted" {
		t.Fatalf("deleted reply = %+v", deleted)
	}
	mu.Lock()
	if len(replies) != 2 || !strings.Contains(replies[1], "cursor=rep-2") {
		t.Fatalf("reply queries = %v", replies)
	}
	mu.Unlock()

	snap, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: reply.Location, Version: reply.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Metadata["parent"] != "1700000001.000100" || !strings.Contains(string(snap.Content), "use the source header") {
		t.Fatalf("reply snapshot = %+v %s", snap.Metadata, snap.Content)
	}
	if _, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: edited.Location, Version: "1700000003.000100",
	}); !errors.Is(err, ingestion.ErrVersionMoved) {
		t.Fatalf("moved reply err = %v", err)
	}
	parentSnap, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: parent.Location, Version: parent.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parentSnap.Metadata["parent"]; ok || !strings.Contains(string(parentSnap.Content), "parent question") {
		t.Fatalf("parent snapshot = %+v %s", parentSnap.Metadata, parentSnap.Content)
	}
}

func TestRepliesRateLimit(t *testing.T) {
	var sleeps []time.Duration
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/conversations.history") {
			_, _ = w.Write([]byte(slackHistoryFixture))
			return
		}
		if mode == "http" {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
	}))
	defer srv.Close()
	for _, which := range []string{"http", "body"} {
		mode = which
		sleeps = nil
		conn := testSlack(t, srv, func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		})
		_, err := conn.Discover(t.Context(), ingestion.Scope{}, "", 10)
		if !errors.Is(err, ingestion.ErrRateLimited) {
			t.Fatalf("%s err = %v", which, err)
		}
		if which == "http" && (len(sleeps) == 0 || len(sleeps) > 2) {
			t.Fatalf("backoff count = %d", len(sleeps))
		}
		for _, d := range sleeps {
			if d > 5*time.Second {
				t.Fatalf("backoff %s", d)
			}
		}
	}
}

func TestReplySecretIsRejected(t *testing.T) {
	const secret = "api_key: s3cr3tvalue"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/conversations.history") {
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","ts":"1700000001.000100","text":"parent"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"messages":[{"type":"message","ts":"1700000002.000100","thread_ts":"1700000001.000100","text":"` + secret + `"}]}`))
	}))
	defer srv.Close()
	conn := testSlack(t, srv, nil)
	_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: "slack://C1/1700000002.000100", Version: "1700000002.000100",
	})
	if !errors.Is(err, ingestion.ErrContentRejected) {
		t.Fatalf("err = %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "s3cr3tvalue") {
		t.Fatal("the secret was copied into the error")
	}
}

func TestPermissionsDenyExternallySharedChannels(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want ingestion.PermissionStatus
		code string
	}{
		"internal":        {`{"ok":true,"channel":{"id":"C1","is_private":false,"is_ext_shared":false}}`, ingestion.PermissionGranted, "reachable"},
		"private":         {`{"ok":true,"channel":{"id":"C1","is_private":true}}`, ingestion.PermissionGranted, "reachable"},
		"slack connect":   {`{"ok":true,"channel":{"id":"C1","is_shared":true,"is_ext_shared":true}}`, ingestion.PermissionDenied, "externally-shared"},
		"pending connect": {`{"ok":true,"channel":{"id":"C1","is_pending_ext_shared":true}}`, ingestion.PermissionDenied, "externally-shared"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			defer srv.Close()
			state, err := testSlack(t, srv, nil).Permissions(t.Context(), ingestion.SourceRef{})
			if err != nil || state.Status != tc.want || state.Code != tc.code {
				t.Fatalf("state = %+v, err = %v", state, err)
			}
		})
	}
}

func testSlack(t *testing.T, srv *httptest.Server, sleep func(context.Context, time.Duration) error) *slack.Connector {
	t.Helper()
	host := strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
	conn, err := slack.NewConnector(slack.ConnectorConfig{
		SourceID: "chat", BaseURL: srv.URL, Token: "token", Hosts: []string{host},
		Channel: "C1", Tracked: true, OverlapSeconds: 300, AllowLoopback: true, Sleep: sleep,
	})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

const slackHistoryFixture = `{
  "ok": true,
  "messages": [{
    "type": "message",
    "user": "U1",
    "text": "parent question",
    "ts": "1700000001.000100",
    "thread_ts": "1700000001.000100",
    "reply_count": 3,
    "reply_users_count": 1,
    "latest_reply": "1700000004.000100"
  }],
  "has_more": false,
  "response_metadata": {"next_cursor": ""}
}`

const slackRepliesPage1 = `{
  "ok": true,
  "messages": [
    {
      "type": "message",
      "user": "U1",
      "text": "parent question",
      "ts": "1700000001.000100",
      "thread_ts": "1700000001.000100",
      "reply_count": 3
    },
    {
      "type": "message",
      "user": "U2",
      "text": "use the source header",
      "ts": "1700000002.000100",
      "thread_ts": "1700000001.000100",
      "parent_user_id": "U1"
    }
  ],
  "has_more": true,
  "response_metadata": {"next_cursor": "rep-2"}
}`

const slackRepliesPage2 = `{
  "ok": true,
  "messages": [
    {
      "type": "message",
      "user": "U2",
      "text": "edited reply",
      "ts": "1700000003.000100",
      "thread_ts": "1700000001.000100",
      "parent_user_id": "U1",
      "edited": {"user": "U2", "ts": "1700000009.000100"}
    },
    {
      "type": "message",
      "subtype": "tombstone",
      "text": "",
      "ts": "1700000004.000100",
      "thread_ts": "1700000001.000100"
    }
  ],
  "has_more": false,
  "response_metadata": {"next_cursor": ""}
}`
