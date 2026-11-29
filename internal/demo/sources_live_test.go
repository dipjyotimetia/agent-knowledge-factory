package demo_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// Test31LiveSyncSourcesRestartAndReplay runs SyncSourcesWorkflow on a real
// Temporal server against PostgreSQL and a local Slack fake. A worker restart
// between runs adds no change or snapshot, the checkpoint survives, and the
// workflow history replays deterministically without a token, a cursor or
// message text. It is skipped unless TEMPORAL_ADDRESS is set.
func Test31LiveSyncSourcesRestartAndReplay(t *testing.T) {
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("TEMPORAL_ADDRESS is unset")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, app := testutil.OpenMigrated(t)
	ws := "srcwf-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		switch r.URL.Path {
		case "/api/conversations.info":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/conversations.history":
			all := []map[string]string{{"ts": "1700000002.000100", "text": "the live sentinel message text"}, {"ts": "1700000001.000100", "text": "older message"}}
			var out []map[string]string
			for _, m := range all {
				if latest := r.URL.Query().Get("latest"); latest == "" || m["ts"] <= latest {
					out = append(out, m)
				}
			}
			if r.URL.Query().Get("limit") == "1" && len(out) > 1 {
				out = out[:1]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "has_more": false, "messages": out})
		}
	}))
	defer srv.Close()
	src := config.Source{ID: "chat", Provider: "slack", Mode: "tracked", BaseURL: srv.URL, AllowHosts: []string{strings.TrimPrefix(srv.URL, "http://")}, Channel: "C1",
		CredentialRef: "env:LIVE_TOKEN", WorkspaceShareable: true, ShareableUntil: "2099-01-01T00:00:00Z", MaxRequests: 100}
	newSyncer := func() *sources.Syncer {
		return &sources.Syncer{Store: sources.Store{DB: app, Workspace: ws}, Sources: []config.Source{src}, AllowLoopback: true,
			Lookup: func(string) string { return "live-token-sentinel" }}
	}
	var c client.Client
	var err error
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(2 * time.Second) {
		if c, err = client.Dial(client.Options{HostPort: address}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	defer c.Close()
	queue := "sources-test-" + uuid.NewString()
	runOnce := func(id string) workflows.SyncSourcesResult {
		w := worker.New(c, queue, worker.Options{})
		w.RegisterWorkflow(workflows.SyncSourcesWorkflow)
		w.RegisterActivity(&workflows.SourceActivities{Syncer: newSyncer()})
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: queue},
			workflows.SyncSourcesWorkflow, workflows.SyncSourcesInput{WorkspaceID: ws, Force: true})
		if err != nil {
			t.Fatal(err)
		}
		var res workflows.SyncSourcesResult
		if err := run.Get(ctx, &res); err != nil {
			t.Fatal(err)
		}
		replay23(ctx, t, c, id, workflows.SyncSourcesWorkflow, "live-token-sentinel", "live sentinel message text", "older message")
		return res
	}
	first := runOnce("sources-1-" + ws)
	if len(first.Sources) != 1 || first.Sources[0].Outcome != "complete" || first.Sources[0].Changes != 2 || first.Sources[0].Snapshots != 2 {
		t.Fatalf("first = %+v", first)
	}
	second := runOnce("sources-2-" + ws)
	if len(second.Sources) != 1 || second.Sources[0].Changes != 0 || second.Sources[0].Snapshots != 0 {
		t.Fatalf("second (a restarted worker) = %+v", second)
	}
	var snapshots, runs int
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM source_snapshots WHERE workspace_id=$1`, ws).Scan(&snapshots); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM source_sync_runs WHERE workspace_id=$1 AND outcome='complete'`, ws).Scan(&runs)
	}); err != nil || snapshots != 2 || runs != 2 {
		t.Fatalf("snapshots=%d runs=%d err=%v", snapshots, runs, err)
	}
}
