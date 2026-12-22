package publication

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// TestLocalFolderPublishesThroughTheSameGates runs local mode (ADR 0027): the
// folder's first revision passes the release gate and stays held until the
// operator lifts the hold, and a later edit with no grounding evidence is
// rejected exactly as a direct push to a Git host would be.
func TestLocalFolderPublishesThroughTheSameGates(t *testing.T) {
	held, files := heldPublicationService(t)
	ctx := t.Context()
	root := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	forge := &publish.Local{Root: root, StateDir: filepath.Join(root, ".akf-state")}
	identity, head, err := forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh workspace bound to the local repository name.
	admin, _ := testutil.OpenMigrated(t)
	ws := held.Workspace + "-local"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	svc := *held
	svc.Workspace, svc.Forge, svc.Identity = ws, forge, identity

	if _, err := svc.RequestRelease(ctx, Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if done, err := svc.Process(ctx); !done || !errors.Is(err, ErrHeld) {
		t.Fatalf("a new workspace is held: processed=%t err=%v", done, err)
	}
	if base, err := svc.Baseline(ctx); err != nil || base.SHA != "" {
		t.Fatalf("nothing is published while held: %+v %v", base, err)
	}

	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Process(ctx); err != nil {
		t.Fatal(err)
	}
	base, err := svc.Baseline(ctx)
	if err != nil || base.SHA != head {
		t.Fatalf("the folder revision is published: %+v %v (want %s)", base, err, head)
	}

	edited := strings.Replace(files["alpha.md"], "marker is `teal`", "marker is `orange`", 1)
	if err := os.WriteFile(filepath.Join(root, "alpha.md"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := svc.Process(ctx); !done || err != nil {
		t.Fatalf("an ungrounded edit is left out: processed=%t err=%v", done, err)
	}
	after, err := svc.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	served, withheld, err := svc.servedTree(ctx, after)
	if err != nil || served["alpha.md"] != files["alpha.md"] || len(withheld) != 1 || withheld[0].Path != "alpha.md" || withheld[0].ServedSHA != base.SHA {
		t.Fatalf("an ungrounded edit is served: %+v %v", withheld, err)
	}
}
