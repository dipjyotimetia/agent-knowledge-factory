//go:build sandbox

package slack_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/slack"
)

func TestSandboxSlackReadsAChannel(t *testing.T) {
	token := os.Getenv("SANDBOX_SLACK_TOKEN")
	channel := os.Getenv("SANDBOX_SLACK_CHANNEL")
	if token == "" || channel == "" {
		t.Fatal("SANDBOX_SLACK_TOKEN and SANDBOX_SLACK_CHANNEL are required")
	}
	conn, err := slack.NewConnector(slack.ConnectorConfig{
		SourceID: "sandbox", BaseURL: "https://slack.com", Token: token,
		Hosts: []string{"slack.com"}, Channel: channel, Tracked: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	found, err := conn.Discover(ctx, ingestion.Scope{}, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Changes) == 0 && found.Next == "" {
		t.Fatal("slack read returned no history")
	}
	for _, ch := range found.Changes {
		if ch.Kind != ingestion.ChangeUpsert || ch.Version == "" {
			continue
		}
		snap, err := conn.Fetch(ctx, ingestion.ImmutableSourceRef{SourceID: ch.SourceID, Location: ch.Location, Version: ch.Version})
		if err != nil {
			t.Fatal(err)
		}
		if snap.Version != ch.Version {
			t.Fatalf("fetched %s at %s, want %s", ch.Location, snap.Version, ch.Version)
		}
		if strings.Contains(string(snap.Content), token) {
			t.Fatal("the slack token was copied into the message")
		}
		break
	}
}
