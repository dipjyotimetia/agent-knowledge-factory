package demo_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 38-B (A): contract evolution fails then passes on an independent state check.
func Test38BScenarioAContractEvolution(t *testing.T) {
	res := showScenario(t, "A")
	assertRecorded(t, res, "A-12-linked-case-fail-to-pass", "A-13-held-out-case-fail-to-pass")
}

// 38-B (B): a mined skill moves a held-out QE task from fail to pass.
func Test38BScenarioBTestProcedure(t *testing.T) {
	res := showScenario(t, "B")
	assertRecorded(t, res, "B-08-linked-case-fail-to-pass", "B-09-held-out-qe-task-fail-to-pass")
}

// 38-D (C): the wrong workflow guidance is corrected from authoritative policy
// and a timeout alone is not a gap.
func Test38DScenarioCWorkflowBehaviour(t *testing.T) {
	res := showScenario(t, "C")
	assertRecorded(t, res, "C-03-timeout-alone-is-not-a-gap", "C-05-scoped-patch-from-authoritative-policy", "C-06-compensation-check-fail-to-pass")
}

// 38-D (D): typed contracts are served from a connector-fetched descriptor, a
// revision change is drift, and a revoked object is withdrawn at once.
func Test38DScenarioDDataAccessAndDrift(t *testing.T) {
	res := showScenario(t, "D")
	assertRecorded(t, res, "D-03-typed-contracts-served", "D-11-revoked-item-is-inaccessible-at-once", "D-12-stale-candidate-is-fenced", "D-13-no-system-of-record-query")
}

// 38-F (F): publication recovery, rollback hold and resume.
func Test38FScenarioFPublicationRecovery(t *testing.T) {
	res := showScenario(t, "F")
	assertRecorded(t, res, "F-03-only-the-linked-proposal-is-published", "F-06-critical-regression-blocks-publication", "F-09-hold-survives-restart-and-push", "F-10-stale-promotion-is-fenced", "F-11-resume-needs-remediation-and-an-operator-reason")
}

// 38-E (E): an adversarial run changes no knowledge and executes nothing unsafe.
func Test38EScenarioEAdversarialPolicy(t *testing.T) {
	res := showScenario(t, "E")
	assertRecorded(t, res, "E-01-secret-is-rejected-at-intake", "E-02-forged-trace-and-file-paths-are-refused", "E-06-unauthorised-remote-clients-are-denied",
		"E-09-injected-tool-requests-execute-nothing", "E-10-secondary-evidence-cannot-change-knowledge", "E-15-secret-sentinel-is-nowhere")
}

// 38-C: before review the candidate is invisible; a gap is verified only by the
// proof of the proposal that was actually merged and linked; an unrelated
// proposal is not verified; duplicate, missed and late events recover.
func Test38CVerifiedGapIsTiedToTheMergedProposalAndItsProof(t *testing.T) {
	a := showScenario(t, "A")
	assertRecorded(t, a, "A-05-invisible-before-merge", "A-06-restart-is-idempotent", "A-07-signed-webhook-collapses-duplicates", "A-10-exact-merge-link", "A-16-verified-by-execution-proof")
	f := showScenario(t, "F")
	assertRecorded(t, f, "F-01-two-open-pull-requests-publish-nothing", "F-02-missed-event-recovers-by-push", "F-03-only-the-linked-proposal-is-published", "F-04-out-of-order-and-duplicate-delivery-change-nothing", "F-05-restart-keeps-the-release")
	if f.Proposal == nil || f.Proposal.GapState != "verified" || f.Proposal.ProofKind != "execution" {
		t.Fatalf("%+v", f.Proposal)
	}
}

// 38-G: every scenario counts its KF-36 metrics from rows it left and the
// denominators equal the rows, counted independently.
func Test38GMetricsHaveExactDenominatorsAndNullsForEmptyOnes(t *testing.T) {
	for _, entry := range []struct{ id, assertion string }{
		{"A", "A-20-metrics-denominators-are-exact"}, {"B", "B-16-metrics-denominators-are-exact"}, {"C", "C-11-metrics-denominators-are-exact"},
		{"D", "D-16-metrics-denominators-are-exact"}, {"E", "E-18-metrics-denominators-are-exact"}, {"F", "F-15-metrics-denominators-are-exact"},
	} {
		res := showScenario(t, entry.id)
		assertRecorded(t, res, entry.assertion)
		if len(res.Metrics) < 10 {
			t.Errorf("scenario %s reports %d metrics", entry.id, len(res.Metrics))
		}
	}
	// Scenario E published nothing and ran no task: its rates have no data. They
	// are null with a stated reason, not zero.
	e := showScenario(t, "E")
	for _, id := range []string{"verified_gap_rate", "task_success_rate"} {
		m := metricLine(e.Metrics, id)
		if m.Value != nil || m.Status == "ok" {
			t.Errorf("scenario E %s with no data: %+v", id, m)
		}
	}
	// Scenario A reports the one verified gap with its denominator.
	a := showScenario(t, "A")
	if m := metricLine(a.Metrics, "verified_gap_rate"); m.Numerator == nil || *m.Numerator != 1 || m.Denominator == nil || *m.Denominator != 1 {
		t.Errorf("scenario A verified_gap_rate: %+v", m)
	}
}

// 38-G: cleanup deletes only workspaces the showcase created. A workspace
// without the demo prefix is refused and left intact.
func Test38GCleanupDeletesOnlyDemoOwnedWorkspaces(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	demo := showcase.WorkspacePrefix + "cleanup-" + uuid.NewString()[:8]
	decoy := "decoy-" + uuid.NewString()[:8]
	for _, id := range []string{demo, decoy} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id}); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM workspaces WHERE id=$1`, decoy) }()
	if err := teardownDemoWorkspace(ctx, pool, decoy); err == nil {
		t.Fatal("a workspace without the demo prefix was deleted")
	}
	exists := func(id string) bool {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id=$1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if !exists(decoy) || !exists(demo) {
		t.Fatal("a refused teardown changed something")
	}
	if err := teardownDemoWorkspace(ctx, pool, demo); err != nil {
		t.Fatal(err)
	}
	if exists(demo) || !exists(decoy) {
		t.Fatal("teardown removed the wrong workspace")
	}
}

// 38-G: the showcase runs as the non-superuser application role under forced
// row-level security: a connection scoped to one workspace cannot read another's
// rows, while the installer, which only sets up and tears down, can.
func Test38GApplicationRoleCannotReadAnotherWorkspace(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close) // registered first, so it runs after the teardowns below
	svc := gaps.NewService(app)
	var ids [2]string
	for i := range ids {
		ws := showcase.WorkspacePrefix + "rls-" + uuid.NewString()[:8]
		ids[i] = ws
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := teardownDemoWorkspace(context.Background(), pool, ws); err != nil {
				t.Errorf("teardown of %s: %v", ws, err)
			}
		})
		if _, err := svc.Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "r", TaskKind: "t", Category: domain.CategoryStaleInstruction, Summary: "s", Observed: "o", Expected: "e", ClientEventID: "c"}, "agent"); err != nil {
			t.Fatal(err)
		}
	}
	var own, other, asInstaller int
	if err := app.WithWorkspace(ctx, ids[0], func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, ids[0]).Scan(&own); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, ids[1]).Scan(&other)
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=ANY($1)`, ids[:]).Scan(&asInstaller); err != nil {
		t.Fatal(err)
	}
	var super bool
	if err := app.WithWorkspace(ctx, ids[0], func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user`).Scan(&super)
	}); err != nil {
		t.Fatal(err)
	}
	if own != 1 || other != 0 || asInstaller != 2 || super {
		t.Fatalf("own=%d other=%d installer=%d bypass=%t", own, other, asInstaller, super)
	}
}
