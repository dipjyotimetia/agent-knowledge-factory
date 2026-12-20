package erasure_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/erasure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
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
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: r.ws, DisplayName: r.ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r rig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, append([]any{r.ws}, args...)...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (r rig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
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
	ctx := t.Context()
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
	ctx := t.Context()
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
		if _, err := erasure.Apply(t.Context(), r.op, r.ws, req); !errors.Is(err, erasure.ErrInput) {
			t.Fatalf("%+v: %v", req, err)
		}
	}
}

func TestLedgerExportReappliesAfterRestore(t *testing.T) {
	r := setup(t)
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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

// seedRun stores a run's start and completion events and reduces them into
// the run summary, as ingestion does.
func (r rig) seedRun(t *testing.T, run string, started, completed string) {
	t.Helper()
	insert := `INSERT INTO experience_events(workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,occurred_at,received_at,
		source,outcome,attributes,payload_digest,expires_at)
		VALUES ($1,gen_random_uuid(),'agent',$2,$3,1,$4,$5,now(),now(),'native',$6,$7::jsonb,repeat('d',64),now()+interval '1 day')`
	r.exec(t, insert, run+"-s", run, "run.started", 1, nil, started)
	r.exec(t, insert, run+"-c", run, "run.completed", 2, "failure", completed)
	r.reduce(t, run)
}

func (r rig) reduce(t *testing.T, run string) {
	t.Helper()
	if err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return experience.ReduceRunTx(ctx, tx, r.ws, "agent", run, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
}

func (r rig) summary(t *testing.T, run string) string {
	t.Helper()
	var out string
	if err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT agent_version||'|'||model||'|'||tool_config_version||'|'||active_revision||'|'||coalesce(check_ref,'')||'|'||
			outcome||'|'||outcome_source FROM experience_run_summaries WHERE workspace_id=$1 AND run_id=$2`, r.ws, run).Scan(&out)
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTermErasureScrubsRunSummaries(t *testing.T) {
	r := setup(t)
	ctx := t.Context()
	const scrubbed = "unknown|unknown|unknown|unknown||failure|agent_reported"
	r.seedRun(t, "run-hit", `{"agent_version":"1.0","model":"jane-q-example-ft"}`, `{"check_ref":"ci/jane-q-example","check_outcome":"success"}`)
	r.seedRun(t, "run-miss", `{"agent_version":"1.0","model":"base"}`, `{"check_ref":"ci/42","check_outcome":"success"}`)
	// A summary that outlived its events still names the term.
	r.seedRun(t, "run-orphan", `{"agent_version":"jane-q-example-agent"}`, `{"check_ref":"ci/7","check_outcome":"success"}`)
	r.exec(t, `DELETE FROM experience_events WHERE workspace_id=$1 AND run_id='run-orphan'`)
	if got := r.summary(t, "run-hit"); got != "1.0|jane-q-example-ft|unknown|unknown|ci/jane-q-example|success|independent_check" {
		t.Fatalf("seeded summary = %s", got)
	}

	rep, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: "Jane-Q-Example", Reason: "data-subject-request", Actor: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["experience_events"] != 2 || rep.Counts["experience_run_summaries"] != 2 {
		t.Fatalf("counts = %v", rep.Counts)
	}
	// The summary is what reducing the scrubbed events gives: the agent's own
	// outcome replaces the erased check.
	if got := r.summary(t, "run-hit"); got != scrubbed {
		t.Fatalf("summary = %s", got)
	}
	if got := r.summary(t, "run-orphan"); got != scrubbed {
		t.Fatalf("orphan summary = %s", got)
	}
	if got := r.summary(t, "run-miss"); got != "1.0|base|unknown|unknown|ci/42|success|independent_check" {
		t.Fatalf("unrelated summary = %s", got)
	}
	// A later event reduces the run again from the scrubbed events and cannot
	// bring the term back.
	r.exec(t, `INSERT INTO experience_events(workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,occurred_at,received_at,
		source,payload_digest,expires_at) VALUES ($1,gen_random_uuid(),'agent','late','run-hit',1,'tool.completed',3,now(),now(),'native',repeat('d',64),now()+interval '1 day')`)
	r.reduce(t, "run-hit")
	if got := r.summary(t, "run-hit"); got != scrubbed {
		t.Fatalf("summary after a later event = %s", got)
	}

	// The ledger names the runs, and a re-apply after a restore scrubs the
	// restored summary again.
	entries, err := erasure.Export(ctx, r.op, r.ws)
	if err != nil || len(entries) != 1 {
		t.Fatalf("export: %v %d", err, len(entries))
	}
	if got := entries[0].Targets["experience_run_summaries"]; len(got) != 2 {
		t.Fatalf("ledger targets = %v", got)
	}
	if got := entries[0].Counts["experience_run_summaries"]; got != float64(2) {
		t.Fatalf("ledger counts = %v", entries[0].Counts)
	}
	r.exec(t, `UPDATE experience_run_summaries SET agent_version='jane-q-example-agent', check_ref='ci/7', outcome='success',
		outcome_source='independent_check' WHERE workspace_id=$1 AND run_id='run-orphan'`)
	res, err := erasure.Reapply(ctx, r.op, r.ws, "ops", entries)
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts["experience_run_summaries"] != 1 {
		t.Fatalf("reapply = %+v", res)
	}
	if got := r.summary(t, "run-orphan"); got != scrubbed {
		t.Fatalf("restored summary = %s", got)
	}
}

// A backup older than the events' expiry restores events the erasure never
// saw, so the ledger does not name them. The re-apply scrubs the events of
// every run the ledger names before it reduces the run again, so the restored
// events cannot rebuild the term into the summary.
func TestReapplyScrubsRestoredEventsOfListedRuns(t *testing.T) {
	r := setup(t)
	ctx := t.Context()
	const started, completed = `{"agent_version":"jane-q-example-agent"}`, `{"check_ref":"ci/jane-q-example","check_outcome":"success"}`
	r.seedRun(t, "run-expired", started, completed)
	r.exec(t, `DELETE FROM experience_events WHERE workspace_id=$1 AND run_id='run-expired'`)
	if _, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: "Jane-Q-Example", Reason: "data-subject-request", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	entries, err := erasure.Export(ctx, r.op, r.ws)
	if err != nil || len(entries) != 1 || len(entries[0].Targets["experience_events"]) != 0 {
		t.Fatalf("export: %v %+v", err, entries)
	}
	// The restore brings back the summary and the expired events.
	r.seedRun(t, "run-expired", started, completed)
	if _, err := erasure.Reapply(ctx, r.op, r.ws, "ops", entries); err != nil {
		t.Fatal(err)
	}
	if got := r.summary(t, "run-expired"); strings.Contains(got, "jane") {
		t.Fatalf("restored events rebuilt the term: %s", got)
	}
	if n := r.count(t, `SELECT count(*) FROM experience_events WHERE workspace_id=$1 AND attributes::text ILIKE '%jane%'`); n != 0 {
		t.Fatalf("restored events still name the term: %d", n)
	}
}

func TestTermErasureIgnoresAttributeNames(t *testing.T) {
	r := setup(t)
	ctx := t.Context()
	r.seedRun(t, "run-1", `{"agent_version":"1.0","model":"base","tool_config_version":"t1"}`, `{"check_ref":"ci/1","check_outcome":"success"}`)
	// Attribute names are schema, not content.
	for _, term := range []string{"model", "version", "check_ref"} {
		rep, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: term, Reason: "takedown", Actor: "ops", DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Counts["experience_events"] != 0 || rep.Counts["experience_run_summaries"] != 0 {
			t.Fatalf("%s: counts = %v", term, rep.Counts)
		}
	}
	// A value still matches, case-insensitively.
	rep, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: "BASE", Reason: "takedown", Actor: "ops", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["experience_events"] != 1 || rep.Counts["experience_run_summaries"] != 1 {
		t.Fatalf("value not matched: %v", rep.Counts)
	}
}

// Claims derived from knowledge are deleted (a governance scan rebuilds them),
// and other derived rows that hold the term are counted as review records.
func TestTermErasureDeletesClaimsAndCountsDerivedRows(t *testing.T) {
	r := setup(t)
	ctx := t.Context()
	receipt, release := uuid.NewString(), uuid.NewString()
	r.exec(t, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
		VALUES($1,$2,1,'',0,repeat('a',40),'tree','policy','dataset','eval','passed','validated','{}')`, receipt)
	r.exec(t, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
		VALUES($1,$2,'o/r',repeat('a',40),'tree','policy','dataset',$3)`, release, receipt)
	claim := `INSERT INTO knowledge_claims(workspace_id,release_id,id,knowledge_uri,identity_key,entity,predicate,normalized_value,origin,content_digest,policy_version)
		VALUES($1,$2,gen_random_uuid(),'okf://x',repeat('1',64),$3,'owner',$4,'pattern',repeat('2',64),'p1')`
	r.exec(t, claim, release, "escalation desk", "Jane Q. Example")
	r.exec(t, claim, release, "jane q. example", "on call")
	r.exec(t, claim, release, "escalation desk", "the duty manager")
	r.exec(t, `INSERT INTO claim_conflicts(workspace_id,id,signature,identity_key,entity,predicate,status,resolution,reason_code,claim_ids,knowledge_uris,policy_version,first_release_id,last_release_id)
		VALUES($1,gen_random_uuid(),repeat('3',64),repeat('1',64),'Jane Q. Example','owner','open','escalated','no-precedence',
		ARRAY[gen_random_uuid(),gen_random_uuid()],ARRAY['okf://x'],'p1',$2,$2)`, release)
	candidate := uuid.NewString()
	r.exec(t, `INSERT INTO learning_candidates(workspace_id,id,detector_version,kind,signature,family,task_kind,failure_class,entity,observed_release,
		window_start,first_seen,last_seen,severity,status)
		VALUES($1,$2,1,'human-correction',repeat('4',64),repeat('5',64),'support','corrected','Jane Q. Example','unknown',now(),now(),now(),'low','observed')`, candidate)
	r.exec(t, `INSERT INTO procedure_candidates(workspace_id,candidate_id,signature,task_kind,scope,entities,steps,first_run_at,last_run_at)
		VALUES($1,$2,repeat('6',64),'support','team',ARRAY['other'],'["call Jane Q. Example"]'::jsonb,now(),now())`, candidate)
	feedback := uuid.NewString()
	r.exec(t, `INSERT INTO feedback(id,workspace_id,knowledge_uri,revision,observation,source_event_id,observation_digest,channel)
		VALUES ($2,$1,'okf://x','r','',gen_random_uuid()::text,repeat('c',64),'http')`, feedback)
	r.exec(t, `INSERT INTO feedback_classifications(workspace_id,feedback_id,seq,kind,scope,scope_id,valid_from,authority,confidence_reason,status,classifier,classifier_version,note)
		VALUES($1,$2,1,'unknown','workspace',$1,now(),'unverified','none','new','deterministic','v1','asked jane q. example')`, feedback)

	rep, err := erasure.Apply(ctx, r.op, r.ws, erasure.Request{Term: subject, Reason: "data-subject-request", Actor: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["knowledge_claims"] != 2 || r.count(t, `SELECT count(*) FROM knowledge_claims WHERE workspace_id=$1`) != 1 {
		t.Fatalf("claims: counts=%v", rep.Counts)
	}
	for _, table := range []string{"claim_conflicts", "learning_candidates", "procedure_candidates", "feedback_classifications"} {
		if rep.ReviewRecords[table] != 1 {
			t.Fatalf("review records = %v (missing %s)", rep.ReviewRecords, table)
		}
	}
	if rep.Notice != "" {
		t.Fatalf("notice without an active quoting item: %q", rep.Notice)
	}
}

// An item quotes a term in its indexed metadata only through a value: an
// alias written with a backslash is found as written, and a term that is a
// metadata key name ("aliases", "lifecycle", "owner") quotes nothing. A slug
// in an item's URI or path quotes it too.
func TestQuotingMatchesMetadataValuesURIAndPath(t *testing.T) {
	r := setup(t)
	item := `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,body,git_sha,path,status,trust_tier,approved,metadata)
		VALUES (gen_random_uuid(),$1,$2,'concept','Plain','Plain text.',repeat('a',40),$3,'stable','reviewed',true,$4::jsonb)`
	r.exec(t, item, "okf://roster", "roster.md", `{"aliases":["CORP\\mquell"],"lifecycle":{"owner":"team-a","complete":true}}`)
	r.exec(t, item, "okf://people/mara-quell", "people/mara-quell.md", `{}`)
	quotes := func(term string) []string {
		t.Helper()
		rep, err := erasure.Apply(t.Context(), r.op, r.ws, erasure.Request{Term: term, Reason: "data-subject-request", Actor: "ops", DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, q := range rep.Quoting {
			out = append(out, q.URI)
		}
		return out
	}
	for term, want := range map[string]string{`corp\mquell`: "okf://roster", "mara-quell": "okf://people/mara-quell", "team-a": "okf://roster"} {
		if got := quotes(term); len(got) != 1 || got[0] != want {
			t.Fatalf("%q quotes %v, want %s", term, got, want)
		}
	}
	for _, term := range []string{"aliases", "lifecycle", "owner", "true"} {
		if got := quotes(term); len(got) != 0 {
			t.Fatalf("key name or JSON literal %q quotes %v", term, got)
		}
	}
}
