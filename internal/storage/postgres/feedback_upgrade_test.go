package postgres_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 29-F: the KF-17 feedback table upgrades in place. Every legacy row is kept,
// marked legacy and classified unverified and unknown, consumed_at is kept as
// legacy metadata and not as proof of use, the owner is derived only where it
// can be verified, and the new tables are workspace-isolated.
func Test29FUpgradePreservesLegacyFeedbackAsUnverifiedUnknown(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "015", 14)
	const ws = "feedback-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, RetentionDays: 10}); err != nil {
		t.Fatal(err)
	}
	var consumed, owned, shared, bare, secretish = uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		exec := func(q string, args ...any) {
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		// A run an experience summary says alice owns, and a run two actors filed gaps for.
		exec(`INSERT INTO experience_run_summaries(workspace_id,run_id,actor_id,reducer_version,created_at,updated_at,expires_at,status,complete,outcome,
			outcome_source,reported_outcome,agent_version,model,tool_config_version,active_revision,first_occurred_at,last_occurred_at,first_received_at,last_received_at,
			event_count,tool_calls,tool_failures,corrections,knowledge_retrieved,knowledge_used,input_tokens,output_tokens,completion_conflict,start_conflict,sequence_conflicts)
			VALUES($1,'run-alice','alice',1,now(),now(),now()+interval '1 day','completed',true,'failure','agent_reported','failure','','','','',now(),now(),now(),now(),
			1,0,0,0,0,0,0,0,false,false,0)`, ws)
		for i, agent := range []string{"actor:bob", "actor:carol"} {
			exec(`INSERT INTO gap_reports(id,workspace_id,agent_id,agent_run_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
				VALUES($1,$2,$3,'run-shared','test','stale-instruction','s','o','e',$4,'new',$4,'f')`, uuid.NewString(), ws, agent, "e"+string(rune('0'+i)))
		}
		exec(`INSERT INTO gap_reports(id,workspace_id,agent_id,agent_run_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
			VALUES($1,$2,'actor:dave','run-dave','test','stale-instruction','s','o','e','e9','new','e9','f')`, uuid.NewString(), ws)
		for _, row := range []struct{ id, run, text string }{
			{consumed, "", "old consumed observation"}, {owned, "run-alice", "owned observation"}, {shared, "run-shared", "ambiguous owner"},
			{bare, "run-dave", "single gap filer"}, {secretish, "", "legacy text that was never redacted: jane.doe@example.com"},
		} {
			exec(`INSERT INTO feedback(id,workspace_id,knowledge_uri,revision,observation,agent_run_id) VALUES($1,$2,'not-a-kb-uri','whatever',$3,NULLIF($4,''))`, row.id, ws, row.text, row.run)
		}
		exec(`UPDATE feedback SET consumed_at='2026-01-02T03:04:05Z' WHERE id=$1`, consumed)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	app, err := postgres.Open(ctx, withDatabaseName(t, appDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	store := feedback.Store{DB: app}
	want := map[string]string{consumed: "unknown", owned: "alice", shared: "unknown", bare: "dave", secretish: "unknown"}
	for id, actor := range want {
		rec, err := store.Get(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if !rec.Legacy || rec.Channel != feedback.ChannelLegacy || rec.ActorRole != "unknown" || rec.ActorID != actor {
			t.Errorf("%s: legacy=%t channel=%s role=%s actor=%s, want actor %s", id, rec.Legacy, rec.Channel, rec.ActorRole, rec.ActorID, actor)
		}
		c := rec.Class
		if c.Kind != feedback.KindUnknown || c.Authority != feedback.AuthorityUnverified || c.Status != feedback.StatusNew || c.Seq != 1 || c.Learnable(rec.ReceivedAt) {
			t.Errorf("%s classification = %+v", id, c)
		}
		if rec.Observation == "" || rec.SourceEventID != "legacy:"+id || rec.ExpiresAt == nil {
			t.Errorf("%s was not preserved: %+v", id, rec)
		}
	}
	var at, digest string
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT consumed_at::text, observation_digest FROM feedback WHERE id=$1`, consumed).Scan(&at, &digest)
	}); err != nil || at == "" || len(digest) != 64 {
		t.Fatalf("consumed_at %q digest %q %v", at, digest, err)
	}
	// Intentional behaviour change: a consumed or unconsumed legacy row is not
	// offered to a curator. A person classifies it first.
	if got, err := store.ListRelevantFeedback(ctx, ws, "", feedback.Workspace(ws), []string{"not-a-kb-uri"}, []string{"run-alice"}, "whatever"); err != nil || len(got) != 0 {
		t.Fatalf("legacy feedback was offered: %d %v", len(got), err)
	}
	// A person can classify it, and then it follows the same rules as new feedback.
	rec, err := store.Decide(ctx, feedback.Reviewer{WorkspaceID: ws, ActorID: "rev-1", Role: auth.RoleReviewer}, owned, feedback.Decision{
		Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace, ReasonCode: "reviewed-legacy"})
	if err != nil || rec.Class.Authority != feedback.AuthorityUnverified || rec.Class.Seq != 2 {
		t.Fatalf("classify legacy: %+v %v", rec, err)
	}
	// The model never sees a migrated row, which predates redaction.
	if res, err := store.ClassifyPending(ctx, ws, upgradeModel{}, feedback.ModelPolicy{Enabled: true, AllowDataTransfer: true}); err != nil || res.Considered != 0 {
		t.Fatalf("a legacy row went to the model: %+v %v", res, err)
	}
	// Row-level security and append-only history hold under the runtime role.
	if err := app.WithWorkspace(ctx, "someone-else", func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM feedback)+(SELECT count(*) FROM feedback_classifications)+(SELECT count(*) FROM proposal_feedback_links)+(SELECT count(*) FROM review_corrections)`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("another workspace sees %d rows", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var enforced int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('feedback_classifications','proposal_feedback_links','review_corrections') AND relrowsecurity AND relforcerowsecurity`).Scan(&enforced)
	}); err != nil || enforced != 3 {
		t.Fatalf("forced row-level security on %d of 3 tables: %v", enforced, err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatalf("applying again must be a no-op: %v", err)
	}
}

type upgradeModel struct{}

func (upgradeModel) Classify(context.Context, feedback.ModelInput) (feedback.ModelOutput, error) {
	return feedback.ModelOutput{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace}, nil
}
