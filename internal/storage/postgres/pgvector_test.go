package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPhase6PgvectorIsForcedAndIndexed(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws, other := "ann-"+uuid.NewString()[:8], "ann-"+uuid.NewString()[:8]
	for _, id := range []string{ws, other} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id}); err != nil {
			t.Fatal(err)
		}
	}
	var forced int
	var indexdef string
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname = 'knowledge_ann_embeddings' AND relrowsecurity AND relforcerowsecurity`).Scan(&forced); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = 'knowledge_ann_embeddings_hnsw'`).Scan(&indexdef)
	}); err != nil {
		t.Fatal(err)
	}
	if forced != 1 || !strings.Contains(strings.ToLower(indexdef), "hnsw") {
		t.Fatalf("forced %d index %s", forced, indexdef)
	}
	vec := "[" + strings.TrimRight(strings.Repeat("0,", 1536), ",") + "]"
	err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
			VALUES ($1, repeat('a', 64), 'm', 'v1', 1536, 'policy', $2::vector)`, ws, vec)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
			VALUES ($1, repeat('b', 64), 'm', 'v1', 1536, 'policy', $2::vector)`, ws, vec)
		return err
	}); err == nil {
		t.Fatal("another workspace wrote the ANN row")
	}
	var seen int
	if err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_ann_embeddings`).Scan(&seen)
	}); err != nil || seen != 0 {
		t.Fatalf("other workspace saw %d rows: %v", seen, err)
	}
}
