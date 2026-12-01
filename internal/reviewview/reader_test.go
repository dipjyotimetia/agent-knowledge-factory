package reviewview_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/reviewview"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
)

func TestReaderListsEmptyWorkspace(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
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
