package erasure_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/erasure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type rig struct {
	admin, app, op *postgres.DB
	ws             string
}

func setup(t *testing.T) rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	r := rig{admin: admin, app: app, op: testutil.OpenOperator(t), ws: "erase-" + uuid.NewString()[:8]}
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: r.ws, DisplayName: r.ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r rig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, append([]any{r.ws}, args...)...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (r rig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, append([]any{r.ws}, args...)...).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func hexDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

const subject = "Jane Q. Example"

func (r rig) seedTerm(t *testing.T) (queryID string) {
	t.Helper()
	queryID = uuid.NewString()
	r.exec(t, `INSERT INTO source_snapshots(id,workspace_id,location,digest,revision,observed_at,content)
		VALUES (gen_random_uuid(),$1,'doc/a','d','r1',now(),'contact jane q. example at the desk'),
		       (gen_random_uuid(),$1,'doc/b','d','r1',now(),'unrelated text')`)
	r.exec(t, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count) VALUES ($2,$1,'who is Jane Q. Example',1),(gen_random_uuid(),$1,'other',1)`, queryID)
	r.exec(t, `INSERT INTO feedback(id,workspace_id,knowledge_uri,revision,observation,source_event_id,observation_digest,channel)
		VALUES (gen_random_uuid(),$1,'okf://x','r','Jane Q. Example said hi',gen_random_uuid()::text,repeat('c',64),'http')`)
	item := uuid.NewString()
	body := "Escalate to Jane Q. Example."
	r.exec(t, `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,body,git_sha,path,status,trust_tier,approved)
		VALUES ($2,$1,'okf://escalation','concept','Escalation',$3,repeat('a',40),'escalation.md','stable','reviewed',true)`, item, body)
	r.exec(t, `INSERT INTO knowledge_sections(workspace_id,knowledge_item_id,ordinal,section_id,body,body_digest,byte_start,byte_end)
		VALUES ($1,$2,0,'s0-aaaaaaaaaaaa',$3,$4,0,10)`, item, body, hexDigest(body))
	r.exec(t, `INSERT INTO knowledge_embeddings(workspace_id,content_digest,model,model_version,dimension,data_policy,embedding)
		VALUES ($1,$2,'m','1',2,'approved','{0.1,0.2}'),($1,repeat('b',64),'m','1',2,'approved','{0.1,0.2}')`, hexDigest(body))
	return queryID
}

func TestTermErasurePurgesAndReportsQuotes(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.seedTerm(t)
	req := erasure.Request{Term: subject, Reason: "data-subject-request", Actor: "ops"}

	if _, err := erasure.Apply(ctx, r.app, r.ws, req); !errors.Is(err, postgres.ErrOperatorRequired) {
		t.Fatalf("app role erased: %v", err)
	}
	dry := req
	dry.DryRun = true
	rep, err := erasure.Apply(ctx, r.op, r.ws, dry)
	if err != nil {
		t.Fatal(err)
	}
	if r.count(t, `SELECT count(*) FROM query_logs WHERE workspace_id=$1`) != 2 || r.count(t, `SELECT count(*) FROM erasure_requests WHERE workspace_id=$1`) != 0 {
		t.Fatal("dry run changed state")
	}
	if len(rep.Quoting) != 1 {
		t.Fatalf("dry run quotes = %v", rep.Quoting)
	}

	rep, err = erasure.Apply(ctx, r.op, r.ws, req)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["source_snapshots"] != 1 || rep.Counts["query_logs"] != 1 || rep.Counts["feedback"] != 1 || rep.Counts["embeddings"] != 1 {
		t.Fatalf("counts = %v", rep.Counts)
	}
	if n := r.count(t, `SELECT count(*) FROM source_snapshots WHERE workspace_id=$1 AND content<>''`); n != 1 {
		t.Fatalf("snapshots with content = %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM source_snapshots WHERE workspace_id=$1 AND purge_reason='erasure' AND purged_at IS NOT NULL`); n != 1 {
		t.Fatal("snapshot purge receipt missing")
	}
	if n := r.count(t, `SELECT count(*) FROM knowledge_embeddings WHERE workspace_id=$1`); n != 1 {
		t.Fatalf("embeddings left = %d", n)
	}
	if len(rep.Quoting) != 1 || rep.Quoting[0].Path != "escalation.md" {
		t.Fatalf("quotes = %v", rep.Quoting)
	}
	// The ledger and the audit log never hold the value.
	var raw string
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT row_to_json(e)::text FROM erasure_requests e WHERE workspace_id=$1`, r.ws).Scan(&raw)
	}); err != nil {
		t.Fatal(err)
	}
	var audits string
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(string_agg(details::text,' '),'') FROM audit_events WHERE workspace_id=$1`, r.ws).Scan(&audits)
	}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{raw, audits} {
		if strings.Contains(strings.ToLower(s), "jane") {
			t.Fatal("the erased value was stored")
		}
	}
	// The ledger is immutable even for the operator, and never deleted.
	err = r.op.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE erasure_requests SET reason_code='other-reason' WHERE workspace_id=$1`, r.ws)
		return err
	})
	if err == nil {
		t.Fatal("ledger row was edited")
	}
}

func TestErasureRefusedUnderLegalHold(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if _, err := r.op.SetLegalHold(ctx, r.ws, true, "litigation", "ops"); err != nil {
		t.Fatal(err)
	}
	_, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: subject, Reason: "takedown", Actor: "ops"})
	if !errors.Is(err, postgres.ErrLegalHold) {
		t.Fatalf("err = %v", err)
	}
}

func TestErasureInputValidation(t *testing.T) {
	r := setup(t)
	for _, req := range []erasure.Request{
		{Term: "abc", Reason: "takedown", Actor: "ops"},
		{Term: subject, SourceID: "s", Location: "l", Reason: "takedown", Actor: "ops"},
		{SourceID: "s", Reason: "takedown", Actor: "ops"},
		{Term: subject, Reason: "Bad Reason", Actor: "ops"},
		{Reason: "takedown", Actor: "ops"},
	} {
		if _, err := erasure.Apply(context.Background(), r.op, r.ws, req); !errors.Is(err, erasure.ErrInput) {
			t.Fatalf("%+v: %v", req, err)
		}
	}
}

func TestLedgerExportReappliesAfterRestore(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	queryID := r.seedTerm(t)
	if _, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: subject, Reason: "data-subject-request", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	entries, err := erasure.Export(ctx, r.op, r.ws)
	if err != nil || len(entries) != 1 {
		t.Fatalf("export: %v %d", err, len(entries))
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "jane") {
		t.Fatal("export holds the value")
	}
	if _, err := erasure.Export(ctx, r.app, r.ws); !errors.Is(err, postgres.ErrOperatorRequired) {
		t.Fatalf("app exported the ledger: %v", err)
	}
	// A restore from an older backup brings the query log row back.
	r.exec(t, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count) VALUES ($2,$1,'who is Jane Q. Example',1)`, queryID)
	res, err := erasure.Reapply(ctx, r.op, r.ws, "ops", entries)
	if err != nil {
		t.Fatal(err)
	}
	if res.Inserted != 0 || res.Counts["query_logs"] != 1 {
		t.Fatalf("reapply = %+v", res)
	}
	if n := r.count(t, `SELECT count(*) FROM query_logs WHERE workspace_id=$1 AND id=$2`, queryID); n != 0 {
		t.Fatal("restored row survived the re-apply")
	}
	if n := r.count(t, `SELECT count(*) FROM erasure_requests WHERE workspace_id=$1 AND reapplied_at IS NOT NULL`); n != 1 {
		t.Fatal("reapply not recorded")
	}
}

func TestSourceObjectErasureRevokesAndReapplies(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.exec(t, `INSERT INTO source_connections(id,workspace_id,provider,scope,credential_ref,source_id) VALUES (gen_random_uuid(),$1,'github','{}','','docs')`)
	snap := uuid.NewString()
	r.exec(t, `INSERT INTO source_snapshots(id,workspace_id,location,digest,revision,observed_at,content,source_id)
		VALUES ($2,$1,'people/jane.md','d','r1',now(),'personal page','docs')`, snap)
	if _, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{SourceID: "docs", Location: "people/jane.md", Reason: "takedown", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM source_snapshots WHERE workspace_id=$1 AND content<>''`); n != 0 {
		t.Fatal("snapshot body kept")
	}
	if n := r.count(t, `SELECT count(*) FROM source_objects WHERE workspace_id=$1 AND source_id='docs' AND location='people/jane.md' AND state='revoked'`); n != 1 {
		t.Fatal("object not revoked")
	}
	entries, err := erasure.Export(ctx, r.op, r.ws)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a restore that lost the revocation.
	r.exec(t, `UPDATE source_objects SET state='active' WHERE workspace_id=$1`)
	res, err := erasure.Reapply(ctx, r.op, r.ws, "ops", entries)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revoked != 1 {
		t.Fatalf("reapply = %+v", res)
	}
	if n := r.count(t, `SELECT count(*) FROM source_objects WHERE workspace_id=$1 AND state='revoked'`); n != 1 {
		t.Fatal("object not re-revoked by digest")
	}
}

func TestTermErasureScrubsExperienceCorrectionText(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	corrected, attributed, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	insert := `INSERT INTO experience_events(workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,occurred_at,received_at,
		source,correction_text,attributes,payload_digest,expires_at)
		VALUES ($1,$2,'agent',$3,'run-1',1,$4,$5,now(),now(),'native',$6,$7::jsonb,repeat('d',64),now()+interval '1 day')`
	r.exec(t, insert, corrected, "c1", "human.corrected", 1, "Ask Jane Q. Example instead", `{}`)
	r.exec(t, insert, attributed, "c2", "tool.completed", 2, nil, `{"note":"paged jane q. example"}`)
	r.exec(t, insert, other, "c3", "human.corrected", 3, "Use the newer runbook", `{"k":"v"}`)

	// The runtime role still cannot edit an event.
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE experience_events SET correction_text=NULL WHERE workspace_id=$1`, r.ws)
		return err
	}); err == nil {
		t.Fatal("the app role updated an experience event")
	}

	rep, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: subject, Reason: "data-subject-request", Actor: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["experience_events"] != 2 {
		t.Fatalf("counts = %v", rep.Counts)
	}
	if n := r.count(t, `SELECT count(*) FROM experience_events WHERE workspace_id=$1 AND (strpos(lower(coalesce(correction_text,'')),'jane')>0 OR strpos(lower(attributes::text),'jane')>0)`); n != 0 {
		t.Fatalf("%d events still hold the term", n)
	}
	if n := r.count(t, `SELECT count(*) FROM experience_events WHERE workspace_id=$1`); n != 3 {
		t.Fatalf("events = %d, the events themselves are kept", n)
	}
	if n := r.count(t, `SELECT count(*) FROM experience_events WHERE workspace_id=$1 AND id=$2 AND correction_text='Use the newer runbook' AND attributes='{"k":"v"}'::jsonb`, other); n != 1 {
		t.Fatal("an unrelated event was changed")
	}
}
