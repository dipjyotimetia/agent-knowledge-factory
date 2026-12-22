package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type replayHarness struct {
	t          *testing.T
	ws, config string
	admin, app *postgres.DB
	baseline   string
	candidate  string
}

func execCorpus(t *testing.T, release string, overlays ...string) string {
	t.Helper()
	root := filepath.Join("..", "..", "examples", "banking", "tests", "execution-corpus")
	dst := t.TempDir()
	for _, dir := range append([]string{"common", release}, overlays...) {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join(root, dir), path)
			raw, err := os.ReadFile(path) // #nosec G304 G122 -- repository fixture
			if err != nil {
				return err
			}
			target := filepath.Join(dst, rel)
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			return os.WriteFile(target, raw, 0o600)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func newReplayHarness(t *testing.T, operator string) *replayHarness {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws := "cli-replay-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	h := &replayHarness{t: t, ws: ws, admin: admin, app: app}
	clock := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	stager := index.NewFixture(t, app)
	stager.Now = func() time.Time { return clock }
	sha := fmt.Sprintf("%040x", 4242)
	if err := stager.Stage(ctx, ws, sha, execCorpus(t, "stale")); err != nil {
		t.Fatal(err)
	}
	h.baseline, h.candidate = uuid.NewString(), uuid.NewString()
	receipt := uuid.NewString()
	reviewedSHA := fmt.Sprintf("%040x", 4243)
	if err := stager.Stage(ctx, ws, reviewedSHA, execCorpus(t, "reviewed")); err != nil {
		t.Fatal(err)
	}
	receipt2 := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, r := range []struct{ id, rel, sha, receipt string }{{h.baseline, "", sha, receipt}, {h.candidate, "", reviewedSHA, receipt2}} {
			if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
				VALUES($1,$2,1,'',0,$3,$4,'policy','dataset','eval','passed','validated','{}')`, ws, r.receipt, r.sha, "tree-"+r.sha); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id) VALUES($1,$2,'o/r',$3,$4,'policy','dataset',$5)`,
				ws, r.id, r.sha, "tree-"+r.sha, r.receipt); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2, active_publication_receipt_id=$3, published_sha=$4, publication_hold=false WHERE id=$1`, ws, h.candidate, receipt2, reviewedSHA)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("workspace:\n  workspace_id: %s\n%s", ws, operator)
	h.config = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(h.config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AKF_OPERATOR_DATABASE_URL", testutil.OperatorDSN())
	t.Setenv("AKF_OPERATOR_ID", "")
	previous := newReplayService
	newReplayService = func(_ config.Config, db *postgres.DB) (*publication.Service, error) {
		idx := index.New(db)
		idx.Now = func() time.Time { return clock }
		return &publication.Service{DB: db, Index: idx, Workspace: ws, PolicyDigest: "policy"}, nil
	}
	t.Cleanup(func() { newReplayService = previous })
	return h
}

func (h *replayHarness) run(args ...string) (string, error) {
	h.t.Helper()
	cmd := newRoot()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"eval"}, args...))
	err := cmd.Execute()
	return out.String() + errOut.String(), err
}

var dataset = filepath.Join("..", "..", "examples", "banking", "tests", "execution-cases.json")

// 35-F: replay is an operator action. Without the configured operator it
// refuses before it opens the database, and a model run needs every explicit
// opt-in.
func Test35FReplayCommandNeedsTheOperatorAndExplicitLiveOptIn(t *testing.T) {
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\n")
	base := []string{"replay", "--config", h.config, "--baseline", h.baseline, "--candidate", h.candidate, "--dataset", dataset}
	noOperator := newReplayHarness(t, "")
	if _, err := noOperator.run("replay", "--config", noOperator.config, "--baseline", noOperator.baseline, "--candidate", noOperator.candidate, "--dataset", dataset); err == nil || !strings.Contains(err.Error(), "operator.actor_id") {
		t.Fatalf("without the operator: %v", err)
	}
	for name, extra := range map[string][]string{
		"model without --live":    {"--runner", "model", "--repetitions", "3", "--pass-threshold", "0.67"},
		"model without threshold": {"--runner", "model", "--live", "--repetitions", "3"},
		"model without reps":      {"--runner", "model", "--live", "--pass-threshold", "0.67"},
		"model without config":    {"--runner", "model", "--live", "--repetitions", "3", "--pass-threshold", "0.67"},
		"unknown runner":          {"--runner", "shell"},
		"bad format":              {"--format", "xml"},
		"too many reps":           {"--repetitions", "11"},
		"bad seed":                {"--seed-policy", "random"},
	} {
		if out, err := h.run(append(append([]string{}, base...), extra...)...); err == nil {
			t.Errorf("%s was accepted: %s", name, out)
		}
	}
	if out, err := h.run("replay", "--config", h.config, "--candidate", h.candidate, "--dataset", dataset); err == nil || !strings.Contains(err.Error(), "baseline") {
		t.Fatalf("a missing baseline: %v %s", err, out)
	}
	if out, err := h.run("replay", "--config", h.config, "--baseline", uuid.NewString(), "--candidate", h.candidate, "--dataset", dataset); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("an unknown baseline: %v %s", err, out)
	}
	var count int
	if err := h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM execution_comparisons WHERE workspace_id=$1`, h.ws).Scan(&count)
	}); err != nil || count != 0 {
		t.Fatalf("a refused replay recorded %d comparisons (%v)", count, err)
	}
}

// 35-A, 35-G: the command replays two releases and prints a machine-readable
// report with a receipt, and the same evaluation id returns the same receipt.
// The markdown report names the limits and the exact command.
func Test35AReplayCommandReportsAndIsRepeatable(t *testing.T) {
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\n")
	args := []string{"replay", "--config", h.config, "--baseline", h.baseline, "--candidate", h.candidate, "--dataset", dataset, "--runner", "fixture", "--repetitions", "1", "--evaluation-id", "cli-1", "--format", "json"}
	// The stale release against the reviewed one.
	out, err := h.run(args...)
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var got struct {
		Receipt struct {
			Digest        string `json:"receipt_digest"`
			Mode          string `json:"mode"`
			CandidateKind string `json:"candidate_kind"`
		} `json:"receipt"`
		Decision struct {
			Outcome string `json:"outcome"`
		} `json:"decision"`
		Report struct {
			Paired struct {
				EligiblePairs int `json:"eligible_pairs"`
			} `json:"paired"`
		} `json:"report"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if got.Decision.Outcome != "pass" || got.Receipt.Mode != "deterministic" || got.Receipt.CandidateKind != "candidate" && got.Receipt.CandidateKind != "release" || got.Report.Paired.EligiblePairs != 16 {
		t.Fatalf("%+v", got)
	}
	again, err := h.run(args...)
	if err != nil {
		t.Fatal(err)
	}
	var second struct {
		Receipt struct {
			Digest string `json:"receipt_digest"`
		} `json:"receipt"`
	}
	if err := json.Unmarshal([]byte(again), &second); err != nil || second.Receipt.Digest != got.Receipt.Digest {
		t.Fatalf("a repeat gave another receipt: %v", err)
	}
	// The same comparison under another key, as a Markdown report.
	stale := h.baseline
	out, err = h.run("replay", "--config", h.config, "--baseline", stale, "--candidate", h.candidate, "--dataset", dataset, "--evaluation-id", "cli-2", "--format", "markdown")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, want := range []string{"Replay report", "deterministic", "Limitations", "Decision: pass", "kfactory eval replay --baseline", "13", "not measured (no model)"} {
		if !strings.Contains(out, want) {
			t.Errorf("the markdown report lacks %q:\n%s", want, out)
		}
	}
	// An empty baseline is explicit and the report says what it compared against.
	if out, err = h.run("replay", "--config", h.config, "--empty-baseline", "--candidate", h.candidate, "--dataset", dataset, "--evaluation-id", "cli-3", "--format", "json"); err != nil || !strings.Contains(out, `"empty":true`) {
		t.Fatalf("%v %s", err, out)
	}
}

// 35-E: the link command records an explicit link and refuses an unknown gap
// or case.
func Test35ELinkCommandRecordsAnExplicitLinkOnly(t *testing.T) {
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\n")
	gap := uuid.NewString()
	if err := h.admin.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
			VALUES($1::uuid,$2,'a','t','stale-instruction','s','o','e',$1::text,'published',$1::text,$1::text)`, gap, h.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	out, err := h.run("link", "--format", "json", "--config", h.config, "--gap", gap, "--case", "exec-dedupe-key", "--dataset", dataset)
	if err != nil || !strings.Contains(out, `"created":true`) {
		t.Fatalf("%v %s", err, out)
	}
	if out, err = h.run("link", "--format", "json", "--config", h.config, "--gap", gap, "--case", "exec-dedupe-key", "--dataset", dataset); err != nil || !strings.Contains(out, `"created":false`) {
		t.Fatalf("a repeated link: %v %s", err, out)
	}
	if _, err = h.run("link", "--format", "json", "--config", h.config, "--gap", gap, "--case", "no-such-case", "--dataset", dataset); err == nil || !strings.Contains(err.Error(), "no such case") {
		t.Fatalf("an unknown case: %v", err)
	}
	if _, err = h.run("link", "--format", "json", "--config", h.config, "--gap", uuid.NewString(), "--case", "exec-dedupe-key", "--dataset", dataset); err == nil || !strings.Contains(err.Error(), "no such gap") {
		t.Fatalf("an unknown gap: %v", err)
	}
	var actor string
	if err := h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT created_by FROM gap_evaluation_links WHERE workspace_id=$1`, h.ws).Scan(&actor)
	}); err != nil || actor != "ops-alice" {
		t.Fatalf("link actor %q %v", actor, err)
	}
}

// The retrieval link command records the link the verification gate reads,
// and only for a case of the configured benchmark.
func TestLinkRetrievalCommandValidatesCaseAgainstBenchmark(t *testing.T) {
	bench, err := filepath.Abs(filepath.Join("..", "..", "examples", "banking", "tests", "retrieval-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\ncuration:\n  retrieval_cases: "+bench+"\n")
	gap := uuid.NewString()
	if err := h.admin.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
			VALUES($1::uuid,$2,'a','t','stale-instruction','s','o','e',$1::text,'published',$1::text,$1::text)`, gap, h.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	out, err := h.run("link", "--format", "json", "--config", h.config, "--retrieval", "--gap", gap, "--case", "id-eventid")
	if err != nil || !strings.Contains(out, `"created":true`) {
		t.Fatalf("%v %s", err, out)
	}
	if out, err = h.run("link", "--format", "json", "--config", h.config, "--retrieval", "--gap", gap, "--case", "id-eventid"); err != nil || !strings.Contains(out, `"created":false`) {
		t.Fatalf("a repeated link: %v %s", err, out)
	}
	if _, err = h.run("link", "--format", "json", "--config", h.config, "--retrieval", "--gap", gap, "--case", "no-such-case"); err == nil || !strings.Contains(err.Error(), "not in the retrieval benchmark") {
		t.Fatalf("an unknown case: %v", err)
	}
	if _, err = h.run("link", "--format", "json", "--config", h.config, "--retrieval", "--gap", uuid.NewString(), "--case", "id-eventid"); err == nil || !strings.Contains(err.Error(), "gap was not found") {
		t.Fatalf("an unknown gap: %v", err)
	}
	var n int
	if err := h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM gap_retrieval_cases WHERE workspace_id=$1 AND gap_id=$2::uuid AND case_id='id-eventid'`, h.ws, gap).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("links %d %v", n, err)
	}
}

// 35-G: show prints metadata only.
func Test35GShowCommandPrintsMetadataOnly(t *testing.T) {
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\n")
	out, err := h.run("replay", "--config", h.config, "--baseline", h.baseline, "--candidate", h.candidate, "--dataset", dataset, "--evaluation-id", "show-1", "--format", "json")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var made struct {
		Receipt struct {
			ComparisonID string `json:"comparison_id"`
		} `json:"receipt"`
	}
	if err := json.Unmarshal([]byte(out), &made); err != nil {
		t.Fatal(err)
	}
	shown, err := h.run("show", "--format", "json", "--config", h.config, made.Receipt.ComparisonID)
	if err != nil || !strings.Contains(shown, made.Receipt.ComparisonID) {
		t.Fatalf("%v %s", err, shown)
	}
	for _, leak := range []string{"Process the queued", "deduplicate by", "POSTED", "purge_ledger", "task_prompt"} {
		if strings.Contains(shown, leak) {
			t.Errorf("show printed %q", leak)
		}
	}
	if _, err := h.run("show", "--format", "json", "--config", h.config, uuid.NewString()); err == nil {
		t.Fatal("an unknown comparison was shown")
	}
}
