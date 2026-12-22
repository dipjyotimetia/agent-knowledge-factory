package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Test27ELearningCommands covers the operator surface: scan, list, show and
// status with the application role, and dismiss with the operator role, a
// reason and an explicit confirmation.
func Test27ELearningCommands(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "learn-cli-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AKF_DATABASE_URL", testutil.AppDSN())
	t.Setenv("AKF_OPERATOR_DATABASE_URL", testutil.OperatorDSN())
	t.Setenv("AKF_OPERATOR_ID", "")
	t.Setenv("AKF_WORKSPACE_ID", "")
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg := func(discovery bool, operator string) string {
		return write(fmt.Sprintf("c-%t-%s.yaml", discovery, operator), fmt.Sprintf(`workspace:
  workspace_id: %s
experience:
  enabled: true
learning:
  discovery_enabled: %t
%s`, ws, discovery, operator))
	}
	withOperator := "operator:\n  actor_id: ops-lead\n"
	run := func(stdin string, args ...string) (string, error) {
		cmd := newRoot()
		var out bytes.Buffer
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader(stdin))
		if args[0] != "dismiss" {
			args = append(args, "--format", "json")
		}
		cmd.SetArgs(append([]string{"learning"}, args...))
		err := cmd.Execute()
		return strings.TrimSpace(out.String()), err
	}

	// Events are received now and occurred just before, so they are in window.
	exp := experience.NewService(app, config.Experience{Enabled: true, RateEventsPerMinute: 100000})
	now := time.Now().UTC()
	exp.Clock = func() time.Time { return now }
	for i, run := range learningtest.Named("three-stale-refs").Runs {
		run.OffsetMinutes = 0
		envs := run.Envelopes("")
		for j := range envs {
			envs[j].OccurredAt = now.Add(-time.Hour).Add(time.Duration(i*10+j) * time.Second).Format(time.RFC3339Nano)
		}
		raw, _ := json.Marshal(map[string]any{"schema_version": 1, "events": envs})
		if _, err := exp.IngestNative(context.Background(), auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: run.Actor}, raw); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := run("", "scan", "--config", cfg(false, withOperator)); err == nil || !strings.Contains(err.Error(), "discovery_enabled is false") {
		t.Fatalf("disabled scan = %v", err)
	}
	out, err := run("", "scan", "--config", cfg(true, withOperator))
	if err != nil {
		t.Fatal(err)
	}
	var scan struct {
		Created  int `json:"candidates_created"`
		Eligible int `json:"became_eligible"`
	}
	if err := json.Unmarshal([]byte(out), &scan); err != nil || scan.Created != 1 || scan.Eligible != 1 {
		t.Fatalf("scan = %q %v", out, err)
	}
	// Listing works while discovery is off, so a backlog can still be reviewed.
	listing, err := run("", "list", "--config", cfg(false, withOperator), "--status", "eligible")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Candidates []struct {
			ID, Status, Kind string
			DistinctRunCount int `json:"distinct_run_count"`
		}
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(listing), &list); err != nil || len(list.Candidates) != 1 || list.Candidates[0].DistinctRunCount != 3 || list.NextCursor != "" {
		t.Fatalf("list = %q %v", listing, err)
	}
	id := list.Candidates[0].ID
	if _, err := run("", "list", "--config", cfg(true, withOperator), "--status", "nope"); err == nil {
		t.Fatal("bad status accepted")
	}
	shown, err := run("", "show", id, "--config", cfg(true, withOperator))
	if err != nil || !strings.Contains(shown, `"signals"`) || !strings.Contains(shown, id) {
		t.Fatalf("show = %q %v", shown, err)
	}
	status, err := run("", "status", "--config", cfg(true, withOperator))
	if err != nil || !strings.Contains(status, `"eligible":1`) || !strings.Contains(status, "classified_stale_ref") {
		t.Fatalf("status = %q %v", status, err)
	}

	// Dismissal: operator config, a valid reason, and a confirmation.
	if _, err := run("", "dismiss", id, "--config", cfg(true, ""), "--reason", "known-issue", "--yes"); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("no operator = %v", err)
	}
	if _, err := run("", "dismiss", id, "--config", cfg(true, withOperator), "--reason", "known-issue"); err == nil || !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("no confirmation = %v", err)
	}
	if _, err := run("", "dismiss", id, "--config", cfg(true, withOperator), "--reason", "because", "--yes"); err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("bad reason = %v", err)
	}
	if _, err := run("", "dismiss", id, "--config", cfg(true, withOperator)); err == nil {
		t.Fatal("dismiss without a reason succeeded")
	}
	// Using the application role instead of the operator role is refused.
	t.Setenv("AKF_OPERATOR_DATABASE_URL", testutil.AppDSN())
	if _, err := run("", "dismiss", id, "--config", cfg(true, withOperator), "--reason", "known-issue", "--yes"); err == nil || !strings.Contains(err.Error(), "akf_operator") {
		t.Fatalf("runtime role dismissal = %v", err)
	}
	t.Setenv("AKF_OPERATOR_DATABASE_URL", testutil.OperatorDSN())
	if out, err := run("", "dismiss", id, "--config", cfg(true, withOperator), "--reason", "known-issue", "--note", "expected during migration", "--yes"); err != nil || !strings.Contains(out, "dismissed "+id) {
		t.Fatalf("dismiss = %q %v", out, err)
	}
	if _, err := run("", "dismiss", id, "--config", cfg(true, withOperator), "--reason", "known-issue", "--yes"); err == nil || !strings.Contains(err.Error(), "observed and eligible") {
		t.Fatalf("second dismissal = %v", err)
	}
	var audited int
	err = admin.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='learning-candidate-dismissed' AND actor='ops-lead' AND object_id=$2`, ws, id).Scan(&audited)
	})
	if err != nil || audited != 1 {
		t.Fatalf("audit = %d %v", audited, err)
	}
}
