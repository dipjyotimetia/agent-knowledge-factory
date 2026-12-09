package reviewview_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/reviewview"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestReaderListsEmptyWorkspace(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	id := "rv-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{
		ID: id, DisplayName: id, KnowledgeRepo: "example/knowledge", KnowledgeRoot: "knowledge",
	}); err != nil {
		t.Fatal(err)
	}
	reader := reviewview.Reader{DB: app}
	proposals, err := reader.Proposals(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(proposals) != 0 {
		t.Fatalf("proposals = %d", len(proposals))
	}
	evals, err := reader.Evaluations(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(evals) != 0 {
		t.Fatalf("evaluations = %d", len(evals))
	}
}

// The reader names the workspace in SQL, so a role that bypasses row-level
// security (the migration role a dev process may serve with) still sees only
// the requested workspace.
func TestReaderFiltersByWorkspaceWithoutRLS(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	ctx := t.Context()
	mine, other := "rv-"+uuid.NewString()[:8], "rv-"+uuid.NewString()[:8]
	for _, ws := range []string{mine, other} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "example/knowledge", KnowledgeRoot: "knowledge"}); err != nil {
			t.Fatal(err)
		}
	}
	err := admin.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision)
			VALUES (gen_random_uuid(),$1,'{}','low','draft','update')`, other); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO evaluation_runs(id,workspace_id,phase,knowledge_sha,passed,failed,critical_regressions,results)
			VALUES (gen_random_uuid(),$1,'before','abc',1,0,0,'{}')`, other)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := reviewview.Reader{DB: admin}
	if rows, err := reader.Proposals(ctx, mine); err != nil || len(rows) != 0 {
		t.Fatalf("proposals of another workspace: %d %v", len(rows), err)
	}
	if rows, err := reader.Evaluations(ctx, mine); err != nil || len(rows) != 0 {
		t.Fatalf("evaluations of another workspace: %d %v", len(rows), err)
	}
	if rows, err := reader.Proposals(ctx, other); err != nil || len(rows) != 1 {
		t.Fatalf("own proposals: %d %v", len(rows), err)
	}
}
