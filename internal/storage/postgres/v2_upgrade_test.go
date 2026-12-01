package postgres_test

import (
	"context"
	"io/fs"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWebhookDigestUpgradeFrom022(t *testing.T) {
	ctx := context.Background()
	admin, _ := databaseAtMigration(t, "023", 21)
	ws := "digest-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO webhook_deliveries(workspace_id, delivery_id) VALUES ($1,'old-delivery')`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var event, digest *string
		if err := tx.QueryRow(ctx, `SELECT event, payload_digest FROM webhook_deliveries WHERE workspace_id=$1 AND delivery_id='old-delivery'`, ws).Scan(&event, &digest); err != nil {
			return err
		}
		if event != nil || digest != nil {
			t.Fatalf("old delivery event=%v digest=%v", event, digest)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestV2UpgradePreservesLegacyVerificationUnderAppRole(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "008", 7)
	const ws = "baseline-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: "Upgrade", KnowledgeRepo: "fixture/knowledge", PublishedSHA: "legacy"}); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,
         client_event_id,state,dedupe_signature,failure_signature) VALUES ($1,$2,'fixture','test','stale-instruction','s','o','e','p','verified','d','f')`,
			uuid.NewString(), ws)
		return err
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
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var held bool
		var sha, proof string
		var release *string
		if err := tx.QueryRow(ctx, `SELECT published_sha, publication_hold, active_release_id::text FROM workspaces WHERE id=$1`, ws).
			Scan(&sha, &held, &release); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT proof_kind FROM gap_reports WHERE workspace_id=$1`, ws).Scan(&proof); err != nil {
			return err
		}
		if sha != "legacy" || !held || release != nil || proof != "legacy-unverified" {
			t.Errorf("upgrade published=%q held=%t release=%v proof=%q", sha, held, release, proof)
		}
		var attemptCount int
		return tx.QueryRow(ctx, `SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1`, ws).Scan(&attemptCount)
	}); err != nil {
		t.Fatal(err)
	}
}

func databaseAtMigration(t *testing.T, through string, expected int) (*postgres.DB, string) {
	t.Helper()
	ctx := context.Background()
	adminDSN := adminDatabaseURL()
	ensureAppRole(t, adminDSN)
	parent, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parent.Close)
	name := "akf_upgrade_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	identifier := pgx.Identifier{name}.Sanitize()
	if _, err := parent.Exec(ctx, "CREATE DATABASE "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := parent.Exec(ctx, "DROP DATABASE "+identifier); err != nil {
			t.Errorf("remove temporary upgrade database: %v", err)
		}
	})
	admin, err := postgres.Open(ctx, withDatabaseName(t, adminDSN, name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	admin.Installer = true
	baseline := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() >= through {
			continue
		}
		data, err := fs.ReadFile(migrations.Files, entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		baseline[entry.Name()] = &fstest.MapFile{Data: data}
	}
	if len(baseline) != expected {
		t.Fatalf("baseline contains %d migrations", len(baseline))
	}
	if err := admin.Migrate(ctx, baseline); err != nil {
		t.Fatal(err)
	}
	return admin, name
}

func Test24UpgradeClearsOpaqueLegacyReferences(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "010", 9)
	for _, ws := range []string{"legacy-one", "legacy-two"} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
			t.Fatal(err)
		}
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			// A path and an ID-shaped legacy value are both removed on upgrade.
			if _, err := tx.Exec(ctx, `INSERT INTO agent_runs(workspace_id,id,task_kind,trace_ref)
				VALUES ($1,'legacy','test','/private/nonexistent/legacy.json')`, ws); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,agent_run_id,task_kind,category,summary,observed,expected,
				trace_ref,client_event_id,state,dedupe_signature,failure_signature)
				VALUES ($1,$2,'fixture','legacy','test','stale-instruction','s','o','e',$3,'p','new','d','f')`,
				uuid.NewString(), ws, "trace:"+uuid.NewString())
			return err
		}); err != nil {
			t.Fatal(err)
		}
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
	for _, ws := range []string{"legacy-one", "legacy-two"} {
		if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			var gaps, runs, liveTraces int
			err := tx.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM gap_reports WHERE trace_ref IS NULL),
				(SELECT count(*) FROM agent_runs WHERE trace_ref IS NULL),
				(SELECT count(*) FROM trace_records)`).Scan(&gaps, &runs, &liveTraces)
			if err == nil && (gaps != 1 || runs != 1 || liveTraces != 0) {
				t.Fatalf("legacy migration counts: gaps=%d runs=%d traces=%d", gaps, runs, liveTraces)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// Test26UpgradeBackfillsRunOutcomeAsUnknown: runs that existed before KF-26
// read as unknown with no outcome source, never as success, and the new tables
// are workspace-isolated under the application role.
func Test26UpgradeBackfillsRunOutcomeAsUnknown(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "011", 10)
	const ws = "exp-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO agent_runs(workspace_id,id,task_kind,finished_at) VALUES ($1,'legacy-run','test',now())`, ws)
		return err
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
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var outcome, source string
		if err := tx.QueryRow(ctx, `SELECT outcome, outcome_source FROM agent_runs WHERE id='legacy-run'`).Scan(&outcome, &source); err != nil {
			return err
		}
		if outcome != "unknown" || source != "none" {
			t.Errorf("legacy run outcome=%q source=%q", outcome, source)
		}
		for _, table := range []string{"experience_events", "experience_knowledge_links", "experience_run_summaries", "ingestion_receipts"} {
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: n=%d err=%v", table, n, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var enforced int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN
			('experience_events','experience_knowledge_links','experience_run_summaries','ingestion_receipts')
			AND relrowsecurity AND relforcerowsecurity`).Scan(&enforced)
	}); err != nil || enforced != 4 {
		t.Fatalf("forced row-level security on %d of 4 tables: %v", enforced, err)
	}
}

func withDatabaseName(t *testing.T, dsn, name string) string {
	t.Helper()
	uri, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	uri.Path = "/" + name
	return uri.String()
}

// 25: upgrading puts every existing workspace into a hold, treats a pointer
// without a verified release as legacy and unavailable, and records the
// bootstrap in the immutable control log. The runtime role cannot lift it.
func Test25UpgradeHoldsExistingWorkspacesAndKeepsLegacyUnavailable(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "011", 10)
	for _, ws := range []string{"was-serving", "was-empty", "already-held"} {
		sha := ""
		if ws == "was-serving" {
			sha = "legacy-sha"
		}
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge", PublishedSHA: sha}); err != nil {
			t.Fatal(err)
		}
		if ws != "already-held" {
			// An operator resumed under the KF-22 baseline, before KF-25 existed.
			if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false,publication_generation=4 WHERE id=$1`, ws)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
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
	type row struct {
		mode, reason, actor string
		generation          int64
		unavailable         bool
		events              int
	}
	want := map[string]row{
		"was-serving":  {"held", "upgrade-bootstrap", "migration", 5, true, 1},
		"was-empty":    {"held", "upgrade-bootstrap", "migration", 5, false, 1},
		"already-held": {"held", "", "", 0, false, 1},
	}
	for ws, expected := range want {
		var got row
		if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT publication_mode,hold_reason_code,hold_actor,publication_generation,retrieval_unavailable,
				(SELECT count(*) FROM publication_control_events WHERE workspace_id=$1) FROM workspaces WHERE id=$1`, ws).
				Scan(&got.mode, &got.reason, &got.actor, &got.generation, &got.unavailable, &got.events)
		}); err != nil {
			t.Fatal(err)
		}
		if got != expected {
			t.Errorf("%s: %+v, want %+v", ws, got, expected)
		}
		err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, ws)
			return err
		})
		if err == nil {
			t.Errorf("%s: the runtime role lifted the upgrade hold", ws)
		}
	}
}

// 27: the learning tables are additive. Existing gaps are untouched, every new
// table has forced row-level security, the runtime role can record candidates
// but cannot dismiss or reopen one, and a candidate with a gap link cannot be
// deleted.
func Test27UpgradeAddsLearningTablesWithoutTouchingExistingData(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "013", 12)
	const ws = "learn-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	gap := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,
			client_event_id,state,dedupe_signature,failure_signature) VALUES ($1,$2,'fixture','test','stale-instruction','s','o','e','p','new','d','f')`, gap, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	// Applying again is a no-op.
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	app, err := postgres.Open(ctx, withDatabaseName(t, appDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	sig := strings.Repeat("a", 64)
	candidate := uuid.NewString()
	insert := func(ctx context.Context, tx pgx.Tx, id, kind string) error {
		_, err := tx.Exec(ctx, `INSERT INTO learning_candidates(workspace_id,id,detector_version,kind,signature,family,task_kind,failure_class,entity,
			observed_release,window_start,first_seen,last_seen,severity,status)
			VALUES ($1,$2,1,$3,$4,$4,'task','stale_ref','kb://a/b','unknown',now(),now(),now(),'high','observed')`, ws, id, kind, sig)
		return err
	}
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, table := range []string{"detector_checkpoints", "learning_candidates", "candidate_signals", "candidate_gap_links"} {
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: n=%d err=%v", table, n, err)
			}
		}
		var existing int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE id=$1 AND state='new'`, gap).Scan(&existing); err != nil || existing != 1 {
			t.Errorf("existing gap: n=%d err=%v", existing, err)
		}
		return insert(ctx, tx, candidate, "recurring-knowledge-failure")
	}); err != nil {
		t.Fatal(err)
	}
	var enforced int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN
			('detector_checkpoints','learning_candidates','candidate_signals','candidate_gap_links') AND relrowsecurity AND relforcerowsecurity`).Scan(&enforced)
	}); err != nil || enforced != 4 {
		t.Fatalf("forced row-level security on %d of 4 tables: %v", enforced, err)
	}
	refused := func(name string, fn func(context.Context, pgx.Tx) error) {
		t.Helper()
		if err := app.WithWorkspace(ctx, ws, fn); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	refused("an unknown kind", func(ctx context.Context, tx pgx.Tx) error { return insert(ctx, tx, uuid.NewString(), "root-cause") })
	refused("dismissal by the runtime role", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='dismissed', dismissed_at=now(), dismissed_by='someone', dismiss_reason_code='known-issue' WHERE id=$1`, candidate)
		return err
	})
	refused("a link whose event id is not the candidate", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO candidate_gap_links(workspace_id,candidate_id,state,client_event_id) VALUES ($1,$2,'pending','candidate:other')`, ws, candidate)
		return err
	})
	// A link ties the candidate down: it cannot be deleted or unlinked.
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO candidate_gap_links(workspace_id,candidate_id,state,client_event_id) VALUES ($1,$2,'pending',$3)`, ws, candidate, "candidate:"+candidate); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='linked' WHERE id=$1`, candidate)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refused("unlinking a candidate", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='observed' WHERE id=$1`, candidate)
		return err
	})
	refused("deleting a linked candidate", func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM learning_candidates WHERE id=$1`, candidate)
		return err
	})
	// Another workspace's session sees no candidate and cannot write one.
	const other = "learn-other"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM learning_candidates`).Scan(&n); err != nil || n != 0 {
			t.Errorf("rows visible across workspaces: n=%d err=%v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// 28: the curator ledger tables are additive. Existing gaps and attempts are
// untouched, every new table has forced row-level security, the runtime role
// can spend a budget but cannot lift a limit, and actions cannot be rewritten.
func Test28UpgradeAddsCuratorLedgerWithoutTouchingExistingData(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "014", 13)
	const ws = "curator-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	gap, attempt := uuid.NewString(), uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,
			client_event_id,state,dedupe_signature,failure_signature) VALUES ($1,$2,'fixture','test','stale-instruction','s','o','e','p','new','d','f')`, gap, ws); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,policy_version,state) VALUES ($1,$2,$3,'legacy','queued')`, ws, attempt, gap)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatalf("applying again must be a no-op: %v", err)
	}
	app, err := postgres.Open(ctx, withDatabaseName(t, appDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	var enforced int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN
			('curator_budgets','curator_actions','curator_payloads','curator_decisions') AND relrowsecurity AND relforcerowsecurity`).Scan(&enforced)
	}); err != nil || enforced != 4 {
		t.Fatalf("forced row-level security on %d of 4 tables: %v", enforced, err)
	}
	insertBudget := `INSERT INTO curator_budgets(workspace_id,attempt_id,max_model_calls,max_source_fetches,max_tokens,max_tool_steps,max_wall_ms,
		max_evidence_bytes,max_output_tokens,started_at,deadline_at) VALUES ($1,$2,4,20,8000,10,120000,65536,1500,now(),now()+interval '2 minutes')`
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, table := range []string{"curator_budgets", "curator_actions", "curator_payloads", "curator_decisions"} {
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: n=%d err=%v", table, n, err)
			}
		}
		var state string
		if err := tx.QueryRow(ctx, `SELECT state FROM investigation_attempts WHERE id=$1`, attempt).Scan(&state); err != nil || state != "queued" {
			t.Errorf("existing attempt: %q %v", state, err)
		}
		_, err := tx.Exec(ctx, insertBudget, ws, attempt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refused := func(what, sql string, args ...any) {
		t.Helper()
		if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		}); err == nil {
			t.Errorf("%s was allowed", what)
		}
	}
	refused("a limit above the hard maximum", `INSERT INTO curator_budgets(workspace_id,attempt_id,max_model_calls,max_source_fetches,max_tokens,max_tool_steps,max_wall_ms,
		max_evidence_bytes,max_output_tokens,started_at,deadline_at) VALUES ($1,$2,99,20,8000,10,120000,65536,1500,now(),now()+interval '2 minutes')`, ws, uuid.NewString())
	refused("lifting a call limit", `UPDATE curator_budgets SET max_model_calls=16 WHERE attempt_id=$1`, attempt)
	refused("spending past the call cap", `UPDATE curator_budgets SET model_calls=5 WHERE attempt_id=$1`, attempt)
	refused("an unknown action kind", `INSERT INTO curator_actions(workspace_id,attempt_id,seq,step,kind,name,outcome) VALUES ($1,$2,0,0,'shell','x','ok')`, ws, attempt)
	refused("a raw prompt in a digest column", `INSERT INTO curator_actions(workspace_id,attempt_id,seq,step,kind,name,outcome,input_digest) VALUES ($1,$2,0,0,'model','x','ok','raw prompt')`, ws, attempt)
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO curator_actions(workspace_id,attempt_id,seq,step,kind,name,outcome) VALUES ($1,$2,0,0,'model','m','ok')`, ws, attempt)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	refused("rewriting an action", `UPDATE curator_actions SET outcome='denied' WHERE attempt_id=$1`, attempt)
	refused("deleting an action", `DELETE FROM curator_actions WHERE attempt_id=$1`, attempt)
	const other = "curator-other"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM curator_budgets`).Scan(&n); err != nil || n != 0 {
			t.Errorf("rows visible across workspaces: n=%d err=%v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, insertBudget, ws, attempt)
		return err
	}); err == nil {
		t.Error("a workspace wrote a budget row for another workspace")
	}
}
