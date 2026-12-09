package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type publicationHarness struct {
	t      *testing.T
	ws     string
	config string
	app    *postgres.DB
}

func newPublicationHarness(t *testing.T, operator string) *publicationHarness {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "cli-" + uuid.NewString()
	forge := publish.NewMemory(strings.Repeat("a", 40), map[string]string{"index.md": "---\nokf_version: \"0.3\"\n---\n# Fixture\n"})
	identity, _, err := forge.Resolve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("workspace:\n  workspace_id: %s\n  knowledge_owner: fixture\n  knowledge_repo: knowledge\n%s", ws, operator)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AKF_DATABASE_URL", testutil.AppDSN())
	t.Setenv("AKF_OPERATOR_DATABASE_URL", testutil.OperatorDSN())
	t.Setenv("AKF_OPERATOR_ID", "")
	previous := newReleaseService
	newReleaseService = func(_ config.Config, db *postgres.DB) (*publication.Service, error) {
		return &publication.Service{DB: db, Index: index.New(db), Forge: forge, Workspace: ws, Identity: identity,
			CasesPath: filepath.Join(t.TempDir(), "missing.json"), PolicyDigest: "fixture"}, nil
	}
	t.Cleanup(func() { newReleaseService = previous })
	return &publicationHarness{t: t, ws: ws, config: path, app: app}
}

func (h *publicationHarness) run(stdin string, args ...string) (string, error) {
	h.t.Helper()
	cmd := newRoot()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append([]string{"publication"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func (h *publicationHarness) state() (generation int64, held bool, events int) {
	h.t.Helper()
	err := h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT publication_generation,publication_hold,
			(SELECT count(*) FROM publication_control_events WHERE workspace_id=$1) FROM workspaces WHERE id=$1`, h.ws).Scan(&generation, &held, &events)
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return generation, held, events
}

const operatorConfig = "operator:\n  actor_id: ops-alice\n"

// 25-G: confirmation, operator identity and idempotency at the CLI boundary.
func Test25GCLIRequiresConfirmationAndConfiguredOperator(t *testing.T) {
	h := newPublicationHarness(t, operatorConfig)
	before, _, events := h.state()
	for name, args := range map[string][]string{
		"no confirmation":    {"hold", "--config", h.config, "--reason", "incident"},
		"no generation":      {"quarantine", "--config", h.config, "--reason", "incident", "--sha", strings.Repeat("b", 40), "--yes"},
		"free text reason":   {"hold", "--config", h.config, "--reason", "because", "--yes"},
		"impersonation flag": {"hold", "--config", h.config, "--reason", "incident", "--yes", "--actor", "ops-bob"},
		"other workspace":    {"hold", "--config", h.config, "--workspace", "someone-else", "--reason", "incident", "--yes"},
		"short sha":          {"rollback", "--config", h.config, "--reason", "incident", "--sha", "abc", "--expected-generation", "0", "--yes"},
	} {
		if _, err := h.run("", args...); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if wrong, err := h.run("not-the-workspace\n", "hold", "--config", h.config, "--reason", "incident"); err == nil {
		t.Errorf("wrong confirmation accepted: %s", wrong)
	}
	if generation, held, n := h.state(); generation != before || n != events || !held && before != 0 {
		t.Fatalf("a refused command changed state: gen=%d held=%t events=%d", generation, held, n)
	}
	// An interactive confirmation works and the audited actor is the configured one.
	if _, err := h.run(h.ws+"\n", "quarantine", "--config", h.config, "--reason", "incident", "--sha", strings.Repeat("b", 40), "--expected-generation", "0"); err != nil {
		t.Fatal(err)
	}
	var actor string
	if err := h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT actor FROM audit_events WHERE workspace_id=$1 AND action='publication-quarantine'`, h.ws).Scan(&actor)
	}); err != nil || actor != "ops-alice" {
		t.Fatalf("audited actor %q %v", actor, err)
	}
}

func Test25GCLIWithoutOperatorConfigurationDoesNothing(t *testing.T) {
	h := newPublicationHarness(t, "")
	if _, err := h.run("", "hold", "--config", h.config, "--reason", "incident", "--yes"); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("hold without an operator: %v", err)
	}
	t.Setenv("AKF_OPERATOR_ID", "ops-alice")
	t.Setenv("AKF_OPERATOR_DATABASE_URL", testutil.AppDSN())
	if _, err := h.run("", "hold", "--config", h.config, "--reason", "incident", "--yes"); err == nil || !strings.Contains(err.Error(), "akf_operator") {
		t.Fatalf("hold over the runtime role: %v", err)
	}
	if _, held, events := h.state(); events != 0 && !held {
		t.Fatalf("state changed: held=%t events=%d", held, events)
	}
}

func Test25GCLIStatusHoldQuarantineAndReplay(t *testing.T) {
	h := newPublicationHarness(t, operatorConfig)
	status, err := h.run("", "status", "--config", h.config)
	if err != nil || !strings.Contains(status, "mode held") || !strings.Contains(status, "generation 0") || !strings.Contains(status, "retrieval available") {
		t.Fatalf("status:\n%s\n%v", status, err)
	}
	hold, err := h.run("", "hold", "--config", h.config, "--reason", "incident", "--yes")
	if err != nil || !strings.Contains(hold, "no-change") {
		t.Fatalf("hold of an already held workspace:\n%s\n%v", hold, err)
	}
	args := []string{"quarantine", "--config", h.config, "--reason", "bad-release", "--sha", strings.Repeat("b", 40), "--expected-generation", "0", "--yes"}
	first, err := h.run("", args...)
	if err != nil || !strings.Contains(first, "generation 0 -> 1") {
		t.Fatalf("quarantine:\n%s\n%v", first, err)
	}
	again, err := h.run("", args...)
	if err != nil || !strings.Contains(again, "replayed") {
		t.Fatalf("replay:\n%s\n%v", again, err)
	}
	status, err = h.run("", "status", "--config", h.config)
	if err != nil || !strings.Contains(status, "generation 1") || !strings.Contains(status, "quarantine "+strings.Repeat("b", 40)+" bad-release") {
		t.Fatalf("status after quarantine:\n%s\n%v", status, err)
	}
	// Resume validates the head under the full gate. This workspace has no
	// evaluation suite, so the gate fails closed and the workspace stays held.
	if out, err := h.run("", "resume", "--config", h.config, "--reason", "remediation-reviewed", "--expected-generation", "1", "--yes"); err == nil {
		t.Fatalf("resume without a suite succeeded:\n%s", out)
	}
	if generation, held, _ := h.state(); generation != 1 || !held {
		t.Fatalf("failed resume changed state: gen=%d held=%t", generation, held)
	}
	if _, err := h.run("", "rollback", "--config", h.config, "--reason", "bad-release", "--sha", strings.Repeat("c", 40), "--expected-generation", "1", "--yes"); err == nil ||
		!strings.Contains(err.Error(), "unknown-release") {
		t.Fatalf("rollback to an unknown commit: %v", err)
	}
	if _, err := h.run("", "clear-quarantine", "--config", h.config, "--reason", "false-positive", "--sha", strings.Repeat("b", 40), "--expected-generation", "1", "--yes"); err == nil {
		t.Fatal("clearing a quarantine needs a readable commit and a passing gate")
	}
	if out, err := h.run("", "status", "--config", h.config); err != nil || !strings.Contains(out, "quarantine "+strings.Repeat("b", 40)) {
		t.Fatalf("quarantine must remain open:\n%s\n%v", out, err)
	}
}

// Status lists the retained releases a rollback may name: passed, not pruned
// and not quarantined.
func TestPublicationStatusListsRollbackTargets(t *testing.T) {
	h := newPublicationHarness(t, operatorConfig)
	status, err := h.run("", "status", "--config", h.config)
	if err != nil || !strings.Contains(status, "rollback_targets none") {
		t.Fatalf("status without releases:\n%s\n%v", status, err)
	}
	good, pruned, quarantined := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	releases := map[string]string{}
	err = h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		for i, sha := range []string{good, pruned, quarantined} {
			receipt, release := uuid.NewString(), uuid.NewString()
			releases[sha] = release
			if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
				VALUES($1,$2,1,'',0,$3,'tree','policy','dataset','eval','passed','validated','{}')`, h.ws, receipt, sha); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id,installed_at)
				SELECT $1,$2,knowledge_repo,$3,'tree','policy','dataset',$4,now()-make_interval(mins => $5) FROM workspaces WHERE id=$1`, h.ws, release, sha, receipt, i); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE knowledge_releases SET pruned_at=now() WHERE workspace_id=$1 AND git_sha=$2`, h.ws, pruned)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.run("", "quarantine", "--config", h.config, "--reason", "incident", "--sha", quarantined, "--expected-generation", "0", "--yes"); err != nil {
		t.Fatal(err)
	}
	status, err = h.run("", "status", "--config", h.config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "rollback_target "+good+" release="+releases[good]) || strings.Contains(status, pruned) ||
		strings.Contains(status, "rollback_target "+quarantined) {
		t.Fatalf("status:\n%s", status)
	}
}
