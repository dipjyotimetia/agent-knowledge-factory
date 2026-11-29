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

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Test26ExperienceImportCommand covers the operator adapters: native and
// otel-json imports bind each run to a configured owner, are audited and
// idempotent, and fail closed when experience is disabled.
func Test26ExperienceImportCommand(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	workspace := "exp-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: workspace, DisplayName: workspace}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AKF_DATABASE_URL", testutil.AppDSN())
	t.Setenv("AKF_WORKSPACE_ID", "")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		path := filepath.Join(base, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	config := func(enabled bool) string {
		return write(fmt.Sprintf("config-%t.yaml", enabled), fmt.Sprintf(`workspace:
  workspace_id: %s
experience:
  enabled: %t
traces:
  operator_actor_id: operator
  run_owners:
    run-cli: banking-qe
    run-otel: banking-qe
`, workspace, enabled))
	}
	run := func(args ...string) (string, error) {
		cmd := newRoot()
		var out bytes.Buffer
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"experience"}, args...))
		err := cmd.Execute()
		return strings.TrimSpace(out.String()), err
	}
	at := time.Now().UTC().Add(-time.Minute)
	event := func(id, runID, typ string, seq int) map[string]any {
		return map[string]any{"schema_version": 1, "client_event_id": id, "run_id": runID, "event_type": typ,
			"occurred_at": at.Format(time.RFC3339), "sequence": seq}
	}
	body, _ := json.Marshal(map[string]any{"schema_version": 1, "events": []any{
		event("cli-1", "run-cli", "run.started", 0), event("cli-2", "run-cli", "run.completed", 1), event("cli-3", "run-unmapped", "run.started", 0)}})
	file := write("batch.json", string(body))

	if out, err := run("import", "--config", config(false), "--file", file); err == nil || out != "" {
		t.Fatalf("disabled import = %q %v", out, err)
	}
	out, err := run("import", "--config", config(true), "--file", file)
	if err != nil {
		t.Fatal(err)
	}
	var counts struct {
		Accepted, Duplicate, Rejected int
		Reasons                       map[string]int
	}
	if err := json.Unmarshal([]byte(strings.ToLower(out)), &counts); err != nil || counts.Accepted != 2 || counts.Rejected != 1 || counts.Reasons["run_owner_unmapped"] != 1 {
		t.Fatalf("import output = %q %v", out, err)
	}
	if out, err = run("import", "--config", config(true), "--file", file); err != nil || !strings.Contains(out, `"duplicate":2`) {
		t.Fatalf("re-import = %q %v", out, err)
	}

	nanos := func(d time.Duration) string { return fmt.Sprint(at.Add(d).UnixNano()) }
	otel := fmt.Sprintf(`{"resourceSpans":[{"resource":{"attributes":[{"key":"akf.run.id","value":{"stringValue":"run-otel"}}]},"scopeSpans":[{"spans":[
	{"traceId":"0af7651916cd43dd8448eb211c80319c","spanId":"b7ad6b7169203331","startTimeUnixNano":%q,"endTimeUnixNano":%q,
	 "attributes":[{"key":"gen_ai.operation.name","value":{"stringValue":"invoke_agent"}}],"status":{"code":2}}]}]}]}`, nanos(0), nanos(time.Second))
	if out, err = run("import", "--config", config(true), "--format", "otel-json", "--file", write("otel.json", otel)); err != nil || !strings.Contains(out, `"accepted":2`) {
		t.Fatalf("otel import = %q %v", out, err)
	}
	if out, err = run("import", "--config", config(true), "--format", "trace-json", "--run-id", "run-cli", "--file", write("trace.json", `{"turns":[{"role":"user","text":"hello"}]}`)); err != nil || !strings.Contains(out, `"accepted":1`) {
		t.Fatalf("trace import = %q %v", out, err)
	}
	if _, err = run("import", "--config", config(true), "--format", "csv", "--file", file); err == nil {
		t.Fatal("unknown format accepted")
	}
	link := filepath.Join(base, "link.json")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if out, err := run("import", "--config", config(true), "--file", link); err == nil || out != "" || strings.Contains(err.Error(), base) {
		t.Fatalf("symlink import = %q %v", out, err)
	}

	var failure, imports int
	if err := admin.WithWorkspace(context.Background(), workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM experience_run_summaries WHERE workspace_id=$1 AND run_id='run-otel' AND outcome='failure' AND actor_id='banking-qe'`, workspace).Scan(&failure); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='experience-import' AND actor='operator'`, workspace).Scan(&imports)
	}); err != nil || failure != 1 || imports < 4 {
		t.Fatalf("persisted state: failure=%d audited imports=%d %v", failure, imports, err)
	}
	if stats, err := run("stats", "--config", config(true)); err != nil || !strings.Contains(stats, `"events":5`) {
		t.Fatalf("stats = %q %v", stats, err)
	}
}
