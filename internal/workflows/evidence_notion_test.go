package workflows_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
)

func TestNotionSourceIsAllowlistedAndPinned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/children") {
			_, _ = w.Write([]byte(`{"object":"list","results":[{"object":"block","id":"b1","type":"paragraph","has_children":false,"paragraph":{"rich_text":[{"type":"text","plain_text":"Do not copy rows."}]}}],"has_more":false,"next_cursor":null,"type":"block","block":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"page","id":"page-1","last_edited_time":"2026-11-01T00:00:00Z","archived":false,"in_trash":false,"parent":{"type":"workspace","workspace":true},"properties":{"title":{"type":"title","title":[{"plain_text":"Notes"}]}}}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
	got, err := workflows.EvidenceFromConfig(context.Background(), config.Config{Dev: true, Sources: []config.Source{{
		ID: "notes", Provider: "notion", BaseURL: srv.URL, Paths: []string{"page-1"}, AllowHosts: []string{host},
	}}}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Revision != "2026-11-01T00:00:00Z" || got[0].Classification != "secondary" || !strings.Contains(got[0].Content, "Do not copy rows.") {
		t.Fatalf("evidence = %+v", got)
	}
}
