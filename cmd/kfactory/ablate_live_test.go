package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

// liveAblationSet is one dataset of the live run and the corpus directories
// its release is built from, as the deterministic ablation test builds them
// (internal/evaluations/replay, TestAblationOfContextAndGraphExpansion).
type liveAblationSet struct {
	name, dataset string
	dirs          []string
}

func liveAblationSets() []liveAblationSet {
	tests := filepath.Join("..", "..", "examples", "banking", "tests")
	return []liveAblationSet{
		{"shipped", filepath.Join(tests, "execution-cases.json"), []string{"common", "reviewed"}},
		{"relational", filepath.Join(tests, "execution-relational-cases.json"), []string{"common", "reviewed", "relational"}},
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
// worst case of every dataset together (cases x repetitions x arms x 2), and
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
		worst[i] = len(ds.Cases) * liveAblationRepetitions * arms * replay.MaxReservationsPerTrial
		total += worst[i]
	}
	if total > budget {
		t.Fatalf("the live ablation needs up to %d model calls; the budget is %d", total, budget)
	}
	t.Logf("model %s, %d repetitions, worst case %d calls of a budget of %d", model, liveAblationRepetitions, total, budget)
	for i, s := range sets {
		h := newLiveAblationHarness(t, model, s.dirs)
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
		t.Logf("%s: report written", s.name)
	}
}

// newLiveAblationHarness is newReplayHarness with one release, built from the
// given corpus directories and made active, and a configuration whose curator
// model is the live runner: Anthropic, the named model, the key from
// AKF_MODEL_API_KEY, and the provider host pinned.
func newLiveAblationHarness(t *testing.T, model string, dirs []string) *replayHarness {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws := "live-ablation-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	h := &replayHarness{t: t, ws: ws, admin: admin, app: app}
	clock := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	stager := index.NewFixture(app)
	stager.Now = func() time.Time { return clock }
	sha := fmt.Sprintf("%040x", 4343)
	if err := stager.Stage(ctx, ws, sha, liveCorpus(t, dirs)); err != nil {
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
	body := fmt.Sprintf(`workspace:
  workspace_id: %s
operator:
  actor_id: ops-live-ablation
curation:
  model:
    enabled: true
    allow_data_transfer: true
    provider: anthropic
    name: %s
    credential_ref: env:AKF_MODEL_API_KEY
    allowed_hosts: [api.anthropic.com]
`, ws, model)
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

// liveCorpus copies the execution corpus directories into one tree, later
// directories over earlier ones.
func liveCorpus(t *testing.T, dirs []string) string {
	t.Helper()
	root := filepath.Join("..", "..", "examples", "banking", "tests", "execution-corpus")
	dst := t.TempDir()
	for _, dir := range dirs {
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
