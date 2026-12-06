package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/jackc/pgx/v5"
)

// Migration 038 copies 1536-dimension vectors cached before migration 028 into
// the ANN table, keeps every other dimension out of it, and leaves a vector
// that is already there as it is.
func TestANNBackfillUpgradeFrom037(t *testing.T) {
	ctx := context.Background()
	admin, _ := databaseAtMigration(t, "038", 34)
	ws := "ann-backfill"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	digest := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	vec := func(n int, first float32) []float32 {
		v := make([]float32, n)
		v[0] = first
		v[n-1] = 0.25
		return v
	}
	legacy, present, small := digest("legacy"), digest("present"), digest("small")
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, r := range []struct {
			digest string
			v      []float32
		}{{legacy, vec(1536, 0.5)}, {present, vec(1536, 0.75)}, {small, vec(64, 1)}} {
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
				VALUES ($1,$2,'m','v',$3,'p',$4)`, ws, r.digest, len(r.v), r.v); err != nil {
				return err
			}
		}
		// A row already in the ANN table keeps its own vector.
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_ann_embeddings (workspace_id, content_digest, model, model_version, dimension, data_policy, embedding)
			SELECT $1, $2, 'm', 'v', 1536, 'p', array_fill(0.125::real, ARRAY[1536])::vector`, ws, present)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatalf("a second run must be a no-op: %v", err)
	}
	got := map[string][2]float64{}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT content_digest, (embedding::real[])[1]::float8, (embedding::real[])[1536]::float8
			FROM knowledge_ann_embeddings WHERE workspace_id = $1`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d string
			var first, last float64
			if err := rows.Scan(&d, &first, &last); err != nil {
				return err
			}
			got[d] = [2]float64{first, last}
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("ANN rows %v, want the two 1536-dimension digests", got)
	}
	if got[legacy] != [2]float64{0.5, 0.25} {
		t.Errorf("backfilled vector %v", got[legacy])
	}
	if got[present] != [2]float64{0.125, 0.125} {
		t.Errorf("existing ANN vector was overwritten: %v", got[present])
	}
	if _, ok := got[small]; ok {
		t.Error("a 64-dimension vector reached the 1536-dimension ANN table")
	}
}
