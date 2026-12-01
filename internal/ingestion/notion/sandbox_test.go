//go:build sandbox

package notion_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/notion"
)

func TestSandboxNotionReadsAPage(t *testing.T) {
	token := os.Getenv("SANDBOX_NOTION_TOKEN")
	page := os.Getenv("SANDBOX_NOTION_PAGE")
	if token == "" || page == "" {
		t.Fatal("SANDBOX_NOTION_TOKEN and SANDBOX_NOTION_PAGE are required")
	}
	conn, err := notion.NewConnector(notion.ConnectorConfig{
		SourceID: "sandbox", BaseURL: "https://api.notion.com", Token: token,
		Hosts: []string{"api.notion.com"}, Roots: []string{page},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	found, err := conn.Discover(ctx, ingestion.Scope{}, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Changes) == 0 {
		t.Fatal("notion read returned no page")
	}
}
