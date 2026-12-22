package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// liveModelID is the form of a model id the live run accepts.
var liveModelID = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

// liveAblationRepetitions is the repetitions of the live run: the minimum a
// live ablation accepts.
const liveAblationRepetitions = 2

// liveAblationSet is one dataset of the live run and the corpus overlays its
// release is built from (on common and reviewed), as the deterministic
// ablation test builds them (internal/evaluations/replay,
// TestAblationOfContextAndGraphExpansion). The relational set runs first: it
// is the smaller one, so a run whose every call fails (a wrong model id or
// key) stops after it.
type liveAblationSet struct {
	name, dataset string
	overlays      []string
}

func liveAblationSets() []liveAblationSet {
	tests := filepath.Join("..", "..", "examples", "banking", "tests")
	return []liveAblationSet{
		{"relational", filepath.Join(tests, "execution-relational-cases.json"), []string{"relational"}},
		{"shipped", filepath.Join(tests, "execution-cases.json"), nil},
	}
}

// TestLiveAblation is the opt-in live strategy ablation of issue #132: every
// dataset through `kfactory eval ablate --runner model --live`, against a
// real model, two repetitions. It is skipped unless AKF_LIVE_ABLATION=1, and
// is run by hand by the Live ablation workflow
// (.github/workflows/live-ablation.yml), which holds the key.
//
// It needs AKF_MODEL_API_KEY (an Anthropic key), AKF_LIVE_ABLATION_MAX_CALLS
// (the call budget of the whole run) and AKF_LIVE_ABLATION_OUT (a directory
// for the reports). AKF_LIVE_ABLATION_MODEL names the model (default
// claude-sonnet-5-5). Before any call it refuses a budget smaller than the
// worst case of every dataset together (cases x repetitions x arms x
// replay.MaxModelTurns), and
// each dataset's run is given its own worst case as --max-model-calls, so the
// run can make no more calls than the budget. The key is read from the
// environment by the configured credential reference and never written.
func TestLiveAblation(t *testing.T) {
	if os.Getenv("AKF_LIVE_ABLATION") != "1" {
		t.Skip("set AKF_LIVE_ABLATION=1 to run the live ablation (it calls a model)")
	}
	if os.Getenv("AKF_MODEL_API_KEY") == "" {
		t.Fatal("the live ablation needs AKF_MODEL_API_KEY")
	}
	out := os.Getenv("AKF_LIVE_ABLATION_OUT")
	if out == "" {
		t.Fatal("the live ablation needs AKF_LIVE_ABLATION_OUT")
	}
	budget, err := strconv.Atoi(os.Getenv("AKF_LIVE_ABLATION_MAX_CALLS"))
	if err != nil || budget <= 0 {
		t.Fatal("the live ablation needs AKF_LIVE_ABLATION_MAX_CALLS, a positive call budget")
	}
	model := os.Getenv("AKF_LIVE_ABLATION_MODEL")
	if model == "" {
		model = "claude-sonnet-5-5"
	}
	// The model is written into a configuration file, and the workflow takes
	// it as an input, so only a plain model id is accepted.
	if !liveModelID.MatchString(model) {
		t.Fatalf("AKF_LIVE_ABLATION_MODEL %q is not a model id", model)
	}
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	arms := len(publication.AblationStrategies())
	sets := liveAblationSets()
	worst := make([]int, len(sets))
	total := 0
	for i, s := range sets {
		ds, err := replay.LoadDataset(s.dataset)
		if err != nil {
			t.Fatal(err)
		}
		worst[i] = len(ds.Cases) * liveAblationRepetitions * arms * replay.MaxModelTurns
		total += worst[i]
	}
	if total > budget {
		t.Fatalf("the live ablation needs up to %d model calls; the budget is %d", total, budget)
	}
	t.Logf("model %s, %d repetitions, worst case %d calls of a budget of %d", model, liveAblationRepetitions, total, budget)
	for i, s := range sets {
		h := newLiveAblationHarness(t, model, s.overlays)
		report := filepath.Join(out, "live-ablation-"+s.name+".json")
		args := []string{"ablate", "--config", h.config, "--dataset", s.dataset, "--runner", "model", "--live",
			"--repetitions", strconv.Itoa(liveAblationRepetitions), "--max-model-calls", strconv.Itoa(worst[i]),
			"--evaluation-id", "live-ablation-" + s.name, "--format", "json", "--out", report}
		if msg, err := h.run(args...); err != nil {
			t.Fatalf("%s: %v %s", s.name, err, msg)
		}
		raw, err := os.ReadFile(report) // #nosec G304 -- the report this test just wrote
		if err != nil {
			t.Fatal(err)
		}
		var rep replay.AblationReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if err := os.WriteFile(filepath.Join(out, "live-ablation-"+s.name+".md"), []byte(rep.Markdown()), 0o600); err != nil {
			t.Fatal(err)
		}
		// The run page's artifact may not be reachable from where the report
		// is read, so the job log carries the whole report: one line per
		// trial, then the Markdown summary.
		for _, line := range trialLines(rep) {
			t.Log(s.name + " " + line)
		}
		t.Log(s.name + " report:\n" + rep.Markdown())
		// A provider error makes a trial invalid, not the run: an arm with no
		// valid trial means the model, the key or the endpoint is wrong, and
		// the next dataset would only spend more on the same error.
		for _, arm := range slices.Sorted(maps.Keys(rep.Arms)) {
			a := rep.Arms[arm]
			t.Logf("%s %s: %d trials, %d valid, %d invalid, %d pass", s.name, arm, a.Trials, a.Valid, a.Invalid, a.Pass)
			if a.Valid == 0 {
				t.Fatalf("%s: arm %s has no valid trial; the report is %s", s.name, arm, report)
			}
		}
	}
}

// newLiveAblationHarness is newReplayHarness with one release, built from
// common, reviewed and the overlays and made active, and a configuration whose curator
// model is the live runner: Anthropic, the named model, the key from
// AKF_MODEL_API_KEY, and the provider host pinned.
func newLiveAblationHarness(t *testing.T, model string, overlays []string) *replayHarness {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws := "live-ablation-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	h := &replayHarness{t: t, ws: ws, admin: admin, app: app}
	clock := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	stager := index.NewFixture(t, app)
	stager.Now = func() time.Time { return clock }
	sha := fmt.Sprintf("%040x", 4343)
	if err := stager.Stage(ctx, ws, sha, execCorpus(t, "reviewed", overlays...)); err != nil {
		t.Fatal(err)
	}
	h.candidate = uuid.NewString()
	receipt := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
			VALUES($1,$2,1,'',0,$3,$4,'policy','dataset','eval','passed','validated','{}')`, ws, receipt, sha, "tree-"+sha); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id) VALUES($1,$2,'o/r',$3,$4,'policy','dataset',$5)`,
			ws, h.candidate, sha, "tree-"+sha, receipt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2, active_publication_receipt_id=$3, published_sha=$4, publication_hold=false WHERE id=$1`, ws, h.candidate, receipt, sha)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("workspace:\n  workspace_id: %s\noperator:\n  actor_id: ops-live-ablation\n", ws)
	if model != "" {
		body += fmt.Sprintf(`curation:
  model:
    enabled: true
    allow_data_transfer: true
    provider: anthropic
    name: %s
    credential_ref: env:AKF_MODEL_API_KEY
    allowed_hosts: [api.anthropic.com]
`, model)
	}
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

// The live run's harness and arguments, run with the fixture runner, give the
// pass counts the deterministic ablation pins: both releases are built and
// read as they are there, so a setup error is found here and not after the
// paid calls of a live run.
func TestLiveAblationHarnessMatchesTheFixtureRun(t *testing.T) {
	want := map[string]map[string]int{
		"shipped":    {"none": 4, "context": 16, "graph": 16},
		"relational": {"none": 0, "context": 0, "graph": 10},
	}
	for _, s := range liveAblationSets() {
		h := newLiveAblationHarness(t, "", s.overlays)
		out, err := h.run("ablate", "--config", h.config, "--dataset", s.dataset, "--evaluation-id", "live-ablation-"+s.name, "--format", "json")
		if err != nil {
			t.Fatalf("%s: %v %s", s.name, err, out)
		}
		var rep replay.AblationReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		for arm, pass := range want[s.name] {
			if got := rep.Arms[arm].Pass; got != pass {
				t.Fatalf("%s %s: %d pass, want %d", s.name, arm, got, pass)
			}
		}
		lines := trialLines(rep)
		if len(lines) == 0 || len(lines) != len(rep.Results) {
			t.Fatalf("%s: %d trial lines for %d results", s.name, len(lines), len(rep.Results))
		}
		for i, r := range rep.Results {
			if !strings.HasPrefix(lines[i], r.Arm+" "+r.CaseID+" #") || !strings.Contains(lines[i], r.TaskOutcome) {
				t.Fatalf("%s: line %q does not describe %s %s", s.name, lines[i], r.Arm, r.CaseID)
			}
		}
	}
}

// trialLines renders each trial of an ablation report on one line: arm, case,
// trial, outcome, tool calls, tokens, reason codes and the checks that did not
// pass. Every field is a stable code or a count from the report, never model
// or provider text, so the lines are safe to print to a job log.
func trialLines(rep replay.AblationReport) []string {
	lines := make([]string, len(rep.Results))
	for i, r := range rep.Results {
		var failed []string
		for _, c := range r.CheckResults {
			if c.Outcome != replay.OutcomePass {
				failed = append(failed, c.Kind+":"+c.ID+"="+c.Outcome)
			}
		}
		lines[i] = fmt.Sprintf("%s %s #%d: %s, %d tools, %d in / %d out tokens, reasons %v, checks not passed %v",
			r.Arm, r.CaseID, r.Trial, r.TaskOutcome, r.ToolCount, r.InputTokens, r.OutputTokens, r.ReasonCodes, failed)
	}
	return lines
}
