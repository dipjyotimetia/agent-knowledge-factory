package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestRetentionPolicyValidate(t *testing.T) {
	if err := (postgres.RetentionPolicy{Classes: map[string]int{"query_logs": 7, "operations": 30}}).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []postgres.RetentionPolicy{
		{Classes: map[string]int{"audit_events": 1}},
		{Classes: map[string]int{"query_logs": -1}},
		{KeepReleases: -1},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	p := postgres.RetentionPolicy{Classes: map[string]int{"query_logs": 3}}
	if p.Days("query_logs", 30) != 3 || p.Days("snapshots", 30) != 30 || p.Days("source_changes", 30) != 120 || p.Days("operations", 30) != 90 {
		t.Fatal("class fallback is wrong")
	}
}

func newRetentionWorkspace(t *testing.T, admin *postgres.DB, days int) string {
	t.Helper()
	ws := "retpol-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge", RetentionDays: days}); err != nil {
		t.Fatal(err)
	}
	return ws
}

func count(t *testing.T, db *postgres.DB, ws, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, append([]any{ws}, args...)...).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func exec(t *testing.T, db *postgres.DB, ws, query string, args ...any) {
	t.Helper()
	if err := db.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, append([]any{ws}, args...)...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionClassOverride(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := newRetentionWorkspace(t, admin, 30)
	exec(t, admin, ws, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,created_at)
		SELECT gen_random_uuid(),$1,'q',1,now()-interval '3 days' FROM generate_series(1,5)`)
	if err := app.EnforceRetention(t.Context(), ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM query_logs WHERE workspace_id=$1`); n != 5 {
		t.Fatalf("workspace window removed %d rows", 5-n)
	}
	policy := postgres.RetentionPolicy{Classes: map[string]int{postgres.ClassQueryLogs: 1}}
	if err := app.EnforceRetention(t.Context(), ws, postgres.RetentionOptions{Policy: &policy}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM query_logs WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("override left %d rows", n)
	}
}

func TestLegalHoldSuspendsRetentionAndIsOperatorOnly(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	operator := testutil.OpenOperator(t)
	ctx := t.Context()
	ws := newRetentionWorkspace(t, admin, 1)
	exec(t, admin, ws, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,created_at) VALUES (gen_random_uuid(),$1,'q',1,now()-interval '5 days')`)

	if _, err := app.SetLegalHold(ctx, ws, true, "litigation", "ops"); !errors.Is(err, postgres.ErrOperatorRequired) {
		t.Fatalf("app set a legal hold: %v", err)
	}
	// The trigger is the database-side layer: a direct update fails too.
	err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET legal_hold=true WHERE id=$1`, ws)
		return err
	})
	if err == nil {
		t.Fatal("app role updated legal_hold directly")
	}
	changed, err := operator.SetLegalHold(ctx, ws, true, "litigation", "ops")
	if err != nil || !changed {
		t.Fatalf("set: %v %v", changed, err)
	}
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM query_logs WHERE workspace_id=$1`); n != 1 {
		t.Fatal("retention deleted under a legal hold")
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='legal-hold-set'`); n != 1 {
		t.Fatal("legal hold not audited")
	}
	if _, err := app.SetLegalHold(ctx, ws, false, "litigation", "ops"); !errors.Is(err, postgres.ErrOperatorRequired) {
		t.Fatalf("app cleared a legal hold: %v", err)
	}
	if _, err := operator.SetLegalHold(ctx, ws, false, "litigation-ended", "ops"); err != nil {
		t.Fatal(err)
	}
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM query_logs WHERE workspace_id=$1`); n != 0 {
		t.Fatal("retention did not resume after the hold")
	}
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// addRelease installs a fake release with one item, one section and one
// cached embedding for its text. It returns the release id and sha.
func addRelease(t *testing.T, admin *postgres.DB, ws string, n int, superseded bool) (string, string) {
	t.Helper()
	sha := fmt.Sprintf("%040x", n+1)
	id, receipt := uuid.NewString(), uuid.NewString()
	body := fmt.Sprintf("release body %d", n)
	exec(t, admin, ws, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,
		dataset_digest,evaluator_digest,outcome,reason,results) VALUES ($1,$2,0,'',0,$3,'t','p','d','e','passed','ok','[]')`, receipt, sha)
	exec(t, admin, ws, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id,installed_at)
		VALUES ($1,$2,'fixture/knowledge',$3,'t','p','d',$4,now()-make_interval(hours=>100-$5::int))`, id, sha, receipt, n)
	item := uuid.NewString()
	var sup any
	if superseded {
		sup = "next"
	}
	exec(t, admin, ws, `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,body,git_sha,path,status,trust_tier,approved,superseded_by)
		VALUES ($2,$1,'okf://item','concept','Item',$3,$4,'item.md','stable','reviewed',true,$5)`, item, body, sha, sup)
	exec(t, admin, ws, `INSERT INTO knowledge_sections(workspace_id,knowledge_item_id,ordinal,section_id,body,body_digest,byte_start,byte_end)
		VALUES ($1,$2,0,'s0-aaaaaaaaaaaa',$3,$4,0,10)`, item, body, digest(body))
	exec(t, admin, ws, `INSERT INTO knowledge_edges(workspace_id,knowledge_item_id,ordinal,kind,target_uri,section_id)
		VALUES ($1,$2,0,'links-to','okf://other','s0-aaaaaaaaaaaa')`, item)
	exec(t, admin, ws, `INSERT INTO knowledge_embeddings(workspace_id,content_digest,model,model_version,dimension,data_policy,embedding,created_at)
		VALUES ($1,$2,'m','1',2,'approved','{0.1,0.2}',now()-interval '2 hours')`, digest(body))
	return id, sha
}

func TestReleasePruningKeepsRollbackTargets(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := newRetentionWorkspace(t, admin, 30)
	ids := make([]string, 6)
	shas := make([]string, 6)
	for i := range ids {
		ids[i], shas[i] = addRelease(t, admin, ws, i, i < 5)
	}
	exec(t, admin, ws, `UPDATE workspaces SET published_sha=$2, active_release_id=$3, last_safe_release_id=$4 WHERE id=$1`, shas[5], ids[5], ids[4])
	// A release named by an open quarantine is kept even though it is old.
	exec(t, admin, ws, `INSERT INTO release_quarantines(workspace_id,id,git_sha,release_id,reason_code,opened_by,opened_generation)
		VALUES ($1,gen_random_uuid(),$2,$3,'bad-content','ops',0)`, shas[0], ids[0])

	// A publication hold keeps everything.
	exec(t, admin, ws, `UPDATE workspaces SET publication_hold=true WHERE id=$1`)
	keep := postgres.RetentionPolicy{KeepReleases: 2}
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{Policy: &keep, BatchSize: 1}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1`); n != 6 {
		t.Fatalf("pruned under a publication hold: %d items left", n)
	}
	exec(t, admin, ws, `UPDATE workspaces SET publication_hold=false WHERE id=$1`)

	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{Policy: &keep, BatchSize: 1}); err != nil {
		t.Fatal(err)
	}
	// Kept: 0 (quarantine), 4 (last safe and recent), 5 (active and recent).
	// Pruned: 1, 2, 3.
	for i, sha := range shas {
		want := 1
		if i >= 1 && i <= 3 {
			want = 0
		}
		if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2`, sha); n != want {
			t.Fatalf("release %d: %d items, want %d", i, n, want)
		}
		// Knowledge edges hang off the item row and are pruned with it.
		if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_edges e JOIN knowledge_items k ON (k.workspace_id,k.id)=(e.workspace_id,e.knowledge_item_id)
			WHERE e.workspace_id=$1 AND k.git_sha=$2`, sha); n != want {
			t.Fatalf("release %d: %d edges, want %d", i, n, want)
		}
		pruned := count(t, admin, ws, `SELECT count(*) FROM knowledge_releases WHERE workspace_id=$1 AND id=$2 AND pruned_at IS NOT NULL`, ids[i])
		if pruned != 1-want {
			t.Fatalf("release %d pruned flag = %d", i, pruned)
		}
		emb := count(t, admin, ws, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1 AND content_digest=$2`, digest(fmt.Sprintf("release body %d", i)))
		if emb != want {
			t.Fatalf("release %d embeddings = %d, want %d", i, emb, want)
		}
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_edges WHERE workspace_id=$1`); n != 3 {
		t.Fatalf("%d edges left, want the 3 of the kept releases", n)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_releases WHERE workspace_id=$1`); n != 6 {
		t.Fatal("release rows must never be deleted")
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='retain-releases'`); n != 1 {
		t.Fatal("pruning not audited")
	}
}

func TestEmbeddingPurgeDropsWithdrawnContent(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := newRetentionWorkspace(t, admin, 30)
	id, sha := addRelease(t, admin, ws, 0, false)
	exec(t, admin, ws, `UPDATE workspaces SET published_sha=$2, active_release_id=$3 WHERE id=$1`, sha, id)
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`); n != 1 {
		t.Fatal("served embedding was purged")
	}
	exec(t, admin, ws, `INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,withdrawn_by,generation_after)
		VALUES ($1,gen_random_uuid(),'okf://item','takedown','ops',1)`)
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`); n != 0 {
		t.Fatal("embedding of withdrawn content was kept")
	}
}

func TestRetentionDeletesFinishedOperationsWithoutReceipts(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := newRetentionWorkspace(t, admin, 30)
	exec(t, admin, ws, `INSERT INTO publication_operations(workspace_id,id,trigger,repository,branch,state,created_at)
		SELECT $1,gen_random_uuid(),'reconcile','fixture/knowledge','main',s,now()-interval '200 days'
		FROM unnest(ARRAY['superseded','promoted','held','queued']) s`)
	withReceipt := uuid.NewString()
	exec(t, admin, ws, `INSERT INTO publication_operations(workspace_id,id,trigger,repository,branch,state,created_at)
		VALUES ($1,$2,'push','fixture/knowledge','main','promoted',now()-interval '200 days')`, withReceipt)
	exec(t, admin, ws, `INSERT INTO publication_receipts(workspace_id,candidate_id,operation_id,lease_token,baseline_sha,generation,git_sha,tree_digest,
		policy_digest,dataset_digest,evaluator_digest,outcome,reason,results) VALUES ($1,gen_random_uuid(),$2,0,'',0,'x','t','p','d','e','passed','ok','[]')`, withReceipt)
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	var states []string
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT state FROM publication_operations WHERE workspace_id=$1 ORDER BY state`, ws)
		if err != nil {
			return err
		}
		states, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[0] != "promoted" || states[1] != "queued" {
		t.Fatalf("operations left: %v (want the receipted promotion and the queued row)", states)
	}
}

func addOrphanEmbeddings(t *testing.T, admin *postgres.DB, ws string, n int) {
	t.Helper()
	exec(t, admin, ws, `INSERT INTO knowledge_embeddings(workspace_id,content_digest,model,model_version,dimension,data_policy,embedding,created_at)
		SELECT $1,encode(sha256(('orphan '||g)::bytea),'hex'),'m','1',2,'approved','{0.1,0.2}',now()-interval '2 hours' FROM generate_series(1,$2::int) g`, n)
}

// A legal hold placed while a pass runs stops the pass at its next batch:
// each batch re-checks the hold under the workspace row lock.
func TestLegalHoldPlacedMidPassStopsRetention(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	operator := testutil.OpenOperator(t)
	ctx := t.Context()
	ws := newRetentionWorkspace(t, admin, 1)
	exec(t, admin, ws, `INSERT INTO publication_candidates(workspace_id,id,tree_digest,expires_at)
		SELECT $1, gen_random_uuid(), repeat('a', 64), now() - interval '1 day' FROM generate_series(1, 3)`)
	exec(t, admin, ws, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,created_at)
		SELECT gen_random_uuid(),$1,'q',1,now()-interval '5 days' FROM generate_series(1,5)`)
	addOrphanEmbeddings(t, admin, ws, 3)
	beats := 0
	heartbeat := func() {
		beats++
		if beats == 1 {
			if _, err := operator.SetLegalHold(ctx, ws, true, "litigation", "ops"); err != nil {
				t.Errorf("set hold mid-pass: %v", err)
			}
		}
	}
	if err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{BatchSize: 1, Heartbeat: heartbeat}); err != nil {
		t.Fatalf("a hold placed mid-pass is not an error: %v", err)
	}
	if beats != 1 {
		t.Fatalf("retention ran %d batches, want 1 before the hold", beats)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM publication_candidates WHERE workspace_id=$1`); n != 2 {
		t.Fatalf("candidates left = %d, want 2 (one batch before the hold)", n)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM query_logs WHERE workspace_id=$1`); n != 5 {
		t.Fatalf("retention deleted %d query logs after the hold", 5-n)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`); n != 3 {
		t.Fatalf("retention deleted %d embeddings after the hold", 3-n)
	}
}

// A pass that stops partway still audits what its committed batches removed.
func TestRetentionAuditsAPartialPass(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := newRetentionWorkspace(t, admin, 30)
	addOrphanEmbeddings(t, admin, ws, 3)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	heartbeat := func() {
		if count(t, admin, ws, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`) < 3 {
			cancel()
		}
	}
	err := app.EnforceRetention(ctx, ws, postgres.RetentionOptions{BatchSize: 1, Heartbeat: heartbeat})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`); n != 2 {
		t.Fatalf("embeddings left = %d, want 2", n)
	}
	if n := count(t, admin, ws, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='retain-embeddings'
		AND (details->>'embeddings_deleted')::int=1 AND (details->>'partial')::boolean`); n != 1 {
		t.Fatal("the partial pass was not audited")
	}
}
