package replay

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// Every fixture finishes only with a status it lists, with any knowledge:
// the list a model is shown is the whole of what the checks can expect.
func TestFixturesFinishOnlyWithAListedStatus(t *testing.T) {
	trees := map[string]Knowledge{"none": {Status: StatusOK}}
	for _, release := range []string{"stale", "reviewed", "relational", "graph"} {
		trees[release] = treeKnowledge(t, release).k
	}
	for _, path := range []string{"examples/banking/tests/execution-cases.json", "examples/banking/tests/execution-relational-cases.json", "examples/banking/tests/execution-graph-cases.json", "examples/banking/showcase/execution-cases.json"} {
		ds, err := LoadDataset(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range ds.Cases {
			fx := mustFixture(t, c.FixtureID)
			for name, k := range trees {
				w := fx.New(c.AllowedTools, c.MaxSteps)
				fx.act(w, c.AgentView(), k)
				status, _ := w.final["status"].(string)
				if !slices.Contains(w.Statuses(), status) {
					t.Errorf("%s with %s knowledge finished %q; %s lists %v", c.CaseID, name, status, fx.ID, w.Statuses())
				}
			}
		}
	}
}

// A dataset cannot expect a final status its fixture does not list, since a
// model runner would never be offered it.
func TestFinalStatusCheckMustBeAListedStatus(t *testing.T) {
	fx := mustFixture(t, "dormant-debit")
	def := checkRegistry["final-field"]
	if _, err := def.decode(json.RawMessage(`{"field":"status","equals":"blocked-dormant"}`), fx); err != nil {
		t.Fatalf("listed status refused: %v", err)
	}
	if _, err := def.decode(json.RawMessage(`{"field":"status","equals":"abstained"}`), fx); err != nil {
		t.Fatalf("abstained refused: %v", err)
	}
	if _, err := def.decode(json.RawMessage(`{"field":"status","equals":"frozen"}`), fx); err == nil {
		t.Fatal("a status the fixture does not list was accepted")
	}
}

// The model is shown every final status the task can end with, the right one
// unmarked among them.
func TestModelPromptListsTheFinalStatuses(t *testing.T) {
	for _, c := range shippedDataset(t).Cases {
		if c.FixtureID != "dormant-debit" {
			continue
		}
		w := mustFixture(t, c.FixtureID).New(c.AllowedTools, c.MaxSteps)
		prompt := ModelRunner{}.Prompt(c.AgentView(), w, Knowledge{Status: StatusOK})
		if !strings.Contains(prompt, "Final statuses this task can end with: abstained, blocked-dormant, debit-failed, debited.") {
			t.Fatalf("prompt does not list the statuses:\n%s", prompt)
		}
		return
	}
	t.Fatal("no dormant-debit case")
}

// slowModel answers after a delay, as a live provider does.
type slowModel struct {
	scriptedModel
	delay time.Duration
}

func (s *slowModel) Complete(ctx context.Context, req curator.CompletionRequest) (curator.CompletionResponse, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return curator.CompletionResponse{}, ctx.Err()
	}
	return s.scriptedModel.Complete(ctx, req)
}

// A model runner gets ModelTurnTimeoutMS per turn even when the case's own limit is
// shorter: the case's limit is set for the deterministic runner, and a live
// call cut off by it would be an invalid trial that says nothing about the
// knowledge.
func TestModelTrialIsNotCutOffByTheCaseTimeout(t *testing.T) {
	ds := dedupeOnly(t)
	ds.Cases[0].TimeoutMS = 100
	req := request(ds, "eval-slow")
	req.Repetitions = 1
	model := &slowModel{reply: reasonedPlan, delay: 300 * time.Millisecond}
	rep, err := Harness{Runner: ModelRunner{Provider: model}}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if a := rep.Arms[ArmCandidate]; a.Invalid != 0 || a.Pass != 1 {
		t.Fatalf("%+v %+v", a, rep.Invalid)
	}
	// A runner that sets no minimum keeps the case's limit.
	slow := slowRunner{delay: 300 * time.Millisecond}
	rep, err = Harness{Runner: slow}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if a := rep.Arms[ArmCandidate]; a.Invalid != 1 || rep.Invalid[0].Reasons[0] != "timeout" {
		t.Fatalf("%+v %+v", a, rep.Invalid)
	}
}

// slowRunner is the fixture runner with a delay and no minimum trial time.
type slowRunner struct {
	FixtureRunner
	delay time.Duration
}

func (s slowRunner) Run(ctx context.Context, task TaskCaseV1, env RunEnvironment, r KnowledgeReader) (Outcome, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	}
	return s.FixtureRunner.Run(ctx, task, env, r)
}

// A plan whose final status is not one it was offered is marked, so a format
// error is told apart from a wrong decision.
func TestUnlistedStatusIsMarked(t *testing.T) {
	ds := dedupeOnly(t)
	req := request(ds, "eval-unlisted")
	req.Repetitions = 1
	for status, want := range map[string]bool{"done": false, "finished": true} {
		reply := `{"calls":[],"final":{"status":"` + status + `"}}`
		runner := ModelRunner{Provider: &scriptedModel{reply: func(string) string { return reply }}}
		rep, err := Harness{Runner: runner}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rep.Results {
			if slices.Contains(r.ReasonCodes, "unlisted-status") != want {
				t.Fatalf("%s: %v", status, r.ReasonCodes)
			}
		}
	}
}
