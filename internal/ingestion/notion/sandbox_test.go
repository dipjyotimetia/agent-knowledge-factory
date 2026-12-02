//go:build sandbox

package notion_test

import (
	"context"
	"os"
	"strings"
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	found, err := conn.Discover(ctx, ingestion.Scope{}, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	var ref ingestion.ImmutableSourceRef
	for _, ch := range found.Changes {
		if ch.Kind == ingestion.ChangeUpsert && ch.Version != "" {
			ref = ingestion.ImmutableSourceRef{SourceID: ch.SourceID, Location: ch.Location, Version: ch.Version}
			break
		}
	}
	if ref.Location == "" {
		t.Fatal("notion discover returned no page to fetch")
	}
	snap, err := conn.Fetch(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != ref.Version || strings.TrimSpace(string(snap.Content)) == "" {
		t.Fatalf("notion fetch returned an empty body for %s@%s (%d bytes)", ref.Location, ref.Version, len(snap.Content))
	}
	if strings.Contains(string(snap.Content), token) {
		t.Fatal("the notion token was copied into the page body")
	}
}
