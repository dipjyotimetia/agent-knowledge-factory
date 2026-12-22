package demo_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestLocalStarterPublishes proves that the folder the onboarding and getting
// started guides tell a newcomer to copy, examples/local, passes the real
// release gate with its own configuration and golden cases. The recorded
// contract files stand in for the sync that reads them from GitHub. It also
// follows the onboarding guide's next step: an edit with no evidence is left
// out, and undoing the edit clears it.
func TestLocalStarterPublishes(t *testing.T) {
	ctx := t.Context()
	admin, app := testutil.OpenMigrated(t)
	ws := "starter-" + uuid.NewString()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(repoRoot(t), "examples/local"))); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	raw := mustRead(t, configPath)
	bound := strings.Replace(raw, "workspace_id: my-knowledge", "workspace_id: "+ws, 1)
	if bound == raw {
		t.Fatal("examples/local/config.yaml no longer names the workspace my-knowledge")
	}
	if err := os.WriteFile(configPath, []byte(bound), 0o600); err != nil {
		t.Fatal(err)
	}
	// Only the file configures this workspace, not the developer's environment.
	noEnv := func(string) string { return "" }
	cfg, err := runtime.LoadConfig(configPath, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if err = admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: cfg.Workspace.DisplayName, KnowledgeRepo: cfg.Workspace.KnowledgeRepo}); err != nil {
		t.Fatal(err)
	}
	knowledge, _, err := runtime.NewIndex(cfg, app, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	release, err := runtime.NewPublication(cfg, app, knowledge, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = (sources.Store{DB: app, Workspace: ws}).Reconcile(ctx, cfg.Sources); err != nil {
		t.Fatal(err)
	}
	if err = admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		// The rows an operator's resume and a source sync leave behind.
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, ws); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO source_access_state(workspace_id,source_id,state,proof,checked_at,expires_at)
			SELECT workspace_id,source_id,'allow','provider',now(),now()+interval '1 day' FROM source_connections WHERE workspace_id=$1
			ON CONFLICT (workspace_id,source_id) DO UPDATE SET state='allow', expires_at=excluded.expires_at`, ws); err != nil {
			return err
		}
		for _, ev := range recordedEvidence(t) {
			id, digest := uuid.NewString(), curator.DigestOf(ev.Content)
			if _, err := tx.Exec(ctx, `INSERT INTO source_snapshots(id,workspace_id,connection_id,source_id,location,digest,revision,observed_at,content,classification,identity_state)
				SELECT $1::uuid,$2,id,source_id,$3,$4,$5,now(),$6,$7,'proven' FROM source_connections WHERE workspace_id=$2 AND source_id='distributed-systems'`,
				id, ws, ev.Location, digest, ev.Revision, ev.Content, ev.Classification); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO source_objects(workspace_id,source_id,location,state,version,digest,snapshot_id) VALUES($1,'distributed-systems',$2,'active',$3,$4,$5::uuid)`,
				ws, ev.Location, ev.Revision, digest, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	publish := func(trigger string) publication.Status {
		t.Helper()
		if _, err := release.RequestRelease(ctx, publication.Request{Trigger: trigger}); err != nil {
			t.Fatal(err)
		}
		if _, err := release.Process(ctx); err != nil {
			t.Fatalf("%s: %v", trigger, err)
		}
		status, err := release.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return status
	}

	first := publish("bootstrap")
	if first.ActiveSHA == "" || len(first.Withheld) != 0 {
		t.Fatalf("the starter was not published whole: %+v", first)
	}

	const page = "events/movement-fields.md"
	path := filepath.Join(dir, "knowledge", page)
	original := mustRead(t, path)
	// The sentence the guide appends with echo.
	edited := original + "Consumers retry for 90 seconds.\n"
	if err = os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	second := publish("operator")
	if len(second.Withheld) != 1 || second.Withheld[0].Path != page || second.Withheld[0].Reason != publication.WithheldClaims {
		t.Fatalf("an edit without evidence was not left out: %+v", second.Withheld)
	}
	item, err := knowledge.Get(ctx, ws, "kb://my-knowledge/events/movement-fields", "")
	if err != nil || strings.Contains(item.Body, "90 seconds") {
		t.Fatalf("agents read an edit without evidence: %v", err)
	}

	if err = os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if third := publish("operator"); len(third.Withheld) != 0 || third.ActiveSHA == second.ActiveSHA {
		t.Fatalf("undoing the edit did not clear it: %+v", third)
	}
}
