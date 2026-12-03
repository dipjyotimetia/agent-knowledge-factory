package notion_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/notion"
)

// last_edited_time has minute resolution. Two edits in one minute must not
// share a version while the page is hot.
func TestHotPageVersionSeparatesSameMinuteEdits(t *testing.T) {
	var text atomic.Value
	text.Store("first draft")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/pages/page-1":
			_, _ = w.Write([]byte(`{"id":"page-1","last_edited_time":"2026-12-02T10:00:00.000Z","archived":false,"properties":{"title":{"type":"title","title":[{"plain_text":"Notes"}]}}}`))
		case "/v1/blocks/page-1/children":
			_, _ = w.Write([]byte(`{"results":[{"id":"b1","type":"paragraph","has_children":false,"paragraph":{"rich_text":[{"plain_text":"` + text.Load().(string) + `"}]}}],"has_more":false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 2, 10, 0, 30, 0, time.UTC)
	conn, err := notion.NewConnector(notion.ConnectorConfig{
		SourceID: "wiki", BaseURL: srv.URL, Token: "token", Hosts: []string{mustHost(srv.URL)},
		Roots: []string{"page-1"}, AllowLoopback: true, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := conn.Discover(context.Background(), ingestion.Scope{}, "", 10)
	if err != nil || len(first.Changes) != 1 {
		t.Fatalf("first discover: %+v %v", first, err)
	}
	v1 := first.Changes[0].Version
	if !strings.Contains(v1, "#") {
		t.Fatalf("hot page version has no digest: %q", v1)
	}
	text.Store("second draft, same minute")
	second, err := conn.Discover(context.Background(), ingestion.Scope{}, "", 10)
	if err != nil || len(second.Changes) != 1 {
		t.Fatalf("second discover: %+v %v", second, err)
	}
	if second.Changes[0].Version == v1 {
		t.Fatalf("same-minute edit kept version %q", v1)
	}
	if _, err := conn.Fetch(context.Background(), ingestion.ImmutableSourceRef{SourceID: "wiki", Location: "notion://page-1", Version: v1}); !errors.Is(err, ingestion.ErrVersionMoved) {
		t.Fatalf("stale hot version: %v", err)
	}
	snap, err := conn.Fetch(context.Background(), ingestion.ImmutableSourceRef{SourceID: "wiki", Location: "notion://page-1", Version: second.Changes[0].Version})
	if err != nil || snap.Version != second.Changes[0].Version || !strings.Contains(string(snap.Content), "second draft") {
		t.Fatalf("fetch current: %+v %v", snap, err)
	}
	// Once the minute has passed the plain time is enough again.
	now = now.Add(10 * time.Minute)
	later, err := conn.Discover(context.Background(), ingestion.Scope{}, "", 10)
	if err != nil || later.Changes[0].Version != "2026-12-02T10:00:00.000Z" {
		t.Fatalf("settled version: %+v %v", later, err)
	}
}
