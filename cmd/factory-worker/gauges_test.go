package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The queue gauges count unfinished operations by state under the workspace's
// row-level security, and the oldest age ignores held operations, which wait
// for an operator rather than for the worker.
func TestPublicationQueueGauges(t *testing.T) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws, other := "queue-"+uuid.NewString()[:8], "queue-"+uuid.NewString()[:8]
	for _, id := range []string{ws, other} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id, KnowledgeRepo: "acme/knowledge"}); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(workspace, state, age string) {
		t.Helper()
		err := app.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO publication_operations(workspace_id,id,trigger,repository,branch,state,created_at)
				VALUES ($1,$2,'push','acme/knowledge','main',$3,now() - $4::interval)`, workspace, uuid.New(), state, age)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(ws, "queued", "10 minutes")
	insert(ws, "queued", "1 minute")
	insert(ws, "validating", "2 minutes")
	insert(ws, "held", "3 days")
	insert(ws, "promoted", "5 days")
	insert(other, "queued", "9 days")

	q, err := readPublicationQueue(ctx, app, ws)
	if err != nil {
		t.Fatal(err)
	}
	if q.depth["queued"] != 2 || q.depth["validating"] != 1 || q.depth["held"] != 1 || q.depth["staged"] != 0 || len(q.depth) != 3 {
		t.Fatalf("depth %v", q.depth)
	}
	if q.oldest < 590 || q.oldest > 1200 {
		t.Fatalf("oldest %v, want about 600s (held and other workspaces excluded)", q.oldest)
	}
	if q.withheld != 0 {
		t.Fatalf("withheld %d without a release", q.withheld)
	}
	receipt := uuid.New()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results,withheld)
			VALUES($1,$2,1,'',0,$3,'tree','policy','dataset','eval','passed','validated','{}','[{"path":"a.md"},{"path":"b.md"}]')`, ws, receipt, strings.Repeat("a", 40)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_publication_receipt_id=$2 WHERE id=$1`, ws, receipt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if q, err = readPublicationQueue(ctx, app, ws); err != nil || q.withheld != 2 {
		t.Fatalf("withheld %d, want 2: %v", q.withheld, err)
	}
	q.record()
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`akf_publication_queue_depth{state="queued"} 2`, `akf_publication_queue_depth{state="staged"} 0`, "akf_publication_withheld_files 2"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("exposition lacks %s", line)
		}
	}
	if strings.Contains(out.String(), ws) {
		t.Error("workspace id reached the exposition")
	}
}
