//go:build sandbox

package sharepoint_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/sharepoint"
)

// TestSandboxSharePointReadsASite is opt-in. It runs only when the
// SANDBOX_SHAREPOINT_* values are present. The app is Entra app-only
// (client credentials) with Sites.Selected on the site under test.
func TestSandboxSharePointReadsASite(t *testing.T) {
	tenant := os.Getenv("SANDBOX_SHAREPOINT_TENANT_ID")
	clientID := os.Getenv("SANDBOX_SHAREPOINT_CLIENT_ID")
	secret := os.Getenv("SANDBOX_SHAREPOINT_CLIENT_SECRET")
	site := os.Getenv("SANDBOX_SHAREPOINT_SITE_ID")
	if tenant == "" || clientID == "" || secret == "" || site == "" {
		t.Skip("SANDBOX_SHAREPOINT_TENANT_ID, SANDBOX_SHAREPOINT_CLIENT_ID, SANDBOX_SHAREPOINT_CLIENT_SECRET and SANDBOX_SHAREPOINT_SITE_ID are required")
	}
	conn, err := sharepoint.NewConnector(sharepoint.ConnectorConfig{
		SourceID: "sandbox", Token: secret, TenantID: tenant, ClientID: clientID, SiteID: site,
		Hosts: []string{"graph.microsoft.com", "login.microsoftonline.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	page, err := conn.Discover(ctx, ingestion.Scope{}, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range page.Changes {
		if ch.Kind != ingestion.ChangeUpsert || ch.Version == "" {
			continue
		}
		snap, err := conn.Fetch(ctx, ingestion.ImmutableSourceRef{SourceID: ch.SourceID, Location: ch.Location, Version: ch.Version})
		if err != nil {
			t.Fatal(err)
		}
		if len(strings.TrimSpace(string(snap.Content))) == 0 || !strings.HasPrefix(snap.Digest, "sha256:") {
			t.Fatalf("empty sandbox snapshot at %s", ch.Location)
		}
		return
	}
	t.Fatal("sandbox site returned no text object")
}
