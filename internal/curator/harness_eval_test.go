package curator_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
)

// The harness eval measures what the curator's harness costs and whether it
// lets a reasonable investigation finish (ADR 0026). Each scenario is a gap
// with an expected decision. The scripted model follows the path a careful
// model takes (look at existing knowledge, list and read the evidence,
// decide), and is charged realistic token counts: the full prompt as input,
// and an output that includes thinking.
//
// Run it with -v to see the table:
//
//	go test -count=1 -run TestHarnessEval -v ./internal/curator/
//
// With AKF_CURATOR_EVAL_LIVE=1 the same scenarios run against a real
// provider (AKF_MODEL_PROVIDER openai|anthropic, AKF_MODEL_BASE_URL,
// AKF_MODEL_NAME, AKF_MODEL_API_KEY, optional AKF_MODEL_EFFORT). That spends
// money and sends the synthetic fixture to the provider, so it is never on
// by default.

// thinkingOutput is the output a thinking model spends on one step.
const thinkingOutput = 1500

// legacyBudget is the default before ADR 0026.
var legacyBudget = curator.Budget{MaxModelCalls: 4, MaxSourceFetches: 20, MaxTokens: 8000, MaxToolSteps: 10, MaxWall: 2 * time.Minute,
	MaxEvidenceBytes: 64 << 10, MaxOutputTokens: 1500}

type evalScenario struct {
	name string
	// setup adjusts the rig to the scenario.
	setup func(r *rig)
	// final is the terminal reply of the scripted model.
	final func() string
	want  string
}

func evalScenarios() []evalScenario {
	return []evalScenario{
		{name: "stale-instruction", setup: func(*rig) {}, final: func() string { return act("propose_patch", validDraft()) }, want: curator.DecisionUpdate},
		{name: "already-correct", setup: func(r *rig) {
			r.backend.base.Files["runbooks/pallet-labelling.md"] = strings.Replace(labelDoc, "label_code", "sscc_code", 1)
		}, final: func() string { return act("abstain", map[string]any{"reason": "no-change-needed"}) }, want: curator.DecisionNoChange},
		{name: "secondary-only", setup: func(r *rig) {
			ev := r.backend.evidence["labelling-policy"]
			ev.Classification = "forum"
			r.backend.evidence["labelling-policy"] = ev
		}, final: func() string { return act("abstain", map[string]any{"reason": "conflicting-sources"}) }, want: curator.DecisionEscalate},
	}
}

// careful is the read path a careful model takes before it decides.
var careful = []map[string]any{
	one("search_knowledge", map[string]any{"query": "pallet label field", "limit": 3}),
	one("list_allowed_sources", map[string]any{"scope": "workspace"}),
	one("read_evidence", map[string]any{"id": "labelling-policy"}),
	one("read_knowledge", map[string]any{"uri": "kb://ops/runbooks/pallet-labelling", "base_release": "rel-1"}),
}

// scriptedPath replies with the careful path, one action per reply or in one
// batch, then the scenario's decision. Input tokens are the real prompt size.
func scriptedPath(batched bool, final string) func(int, curator.CompletionRequest) step {
	var replies []string
	if batched {
		replies = append(replies, batch(careful...))
	} else {
		for _, a := range careful {
			replies = append(replies, act(a["action"].(string), a["args"]))
		}
	}
	replies = append(replies, final)
	return func(i int, req curator.CompletionRequest) step {
		text := final
		if i < len(replies) {
			text = replies[i]
		}
		// A provider never returns more than max_tokens. A reply cut short by
		// it is not a usable action.
		out := min(thinkingOutput, req.MaxTokens)
		if out < thinkingOutput {
			text = "{"
		}
		return step{text: text, in: int(curator.EstimateTokens(req.System) + curator.EstimateTokens(req.User)), out: out}
	}
}

type evalResult struct {
	decision, reason string
	calls            int
	tokens           int64
}

func runEval(t *testing.T, sc evalScenario, budget curator.Budget, batched bool) evalResult {
	t.Helper()
	r := newRig(t)
	sc.setup(r)
	r.ic.Budget = budget
	r.provider.dynamic = scriptedPath(batched, sc.final())
	dec, err := r.run()
	if err != nil {
		t.Fatal(err)
	}
	return evalResult{decision: dec.Decision, reason: strings.Trim(dec.AbstainReason+":"+dec.ReasonDetail, ":"), calls: dec.Budget.ModelCalls, tokens: dec.Budget.Tokens}
}

func TestHarnessEval(t *testing.T) {
	type arm struct {
		name    string
		budget  curator.Budget
		batched bool
	}
	arms := []arm{
		{"legacy-budget", legacyBudget, false},
		{"default-budget", curator.DefaultBudget(), false},
		{"default-budget-batched", curator.DefaultBudget(), true},
	}
	var table strings.Builder
	fmt.Fprintf(&table, "\n%-24s %-18s %-22s %-34s %5s %7s\n", "arm", "scenario", "decision", "stop", "calls", "tokens")
	passed := map[string]int{}
	for _, a := range arms {
		for _, sc := range evalScenarios() {
			res := runEval(t, sc, a.budget, a.batched)
			ok := res.decision == sc.want
			if ok {
				passed[a.name]++
			}
			fmt.Fprintf(&table, "%-24s %-18s %-22s %-34s %5d %7d\n", a.name, sc.name, res.decision, res.reason, res.calls, res.tokens)
		}
	}
	t.Log(table.String())
	total := len(evalScenarios())
	// The defaults must let every careful investigation reach its decision.
	if passed["default-budget"] != total || passed["default-budget-batched"] != total {
		t.Fatalf("the default budget cut a careful investigation short: %v", passed)
	}
	// The record of why the defaults moved: the old budget could not.
	if passed["legacy-budget"] == total {
		t.Fatalf("the legacy budget finished every scenario; revisit ADR 0026: %v", passed)
	}
}

// Batching the independent reads costs fewer calls and fewer tokens than the
// same reads one per reply, because every call resends the transcript.
func TestHarnessEvalBatchingSavesCalls(t *testing.T) {
	sc := evalScenarios()[0]
	serial := runEval(t, sc, curator.DefaultBudget(), false)
	batched := runEval(t, sc, curator.DefaultBudget(), true)
	if batched.decision != sc.want || batched.calls >= serial.calls || batched.tokens >= serial.tokens {
		t.Fatalf("serial=%+v batched=%+v", serial, batched)
	}
}

// TestHarnessEvalLive runs the scenarios against a real provider. Opt-in.
func TestHarnessEvalLive(t *testing.T) {
	if os.Getenv("AKF_CURATOR_EVAL_LIVE") != "1" {
		t.Skip("set AKF_CURATOR_EVAL_LIVE=1 and the AKF_MODEL_* variables to run the live harness eval")
	}
	base, name, key := os.Getenv("AKF_MODEL_BASE_URL"), os.Getenv("AKF_MODEL_NAME"), os.Getenv("AKF_MODEL_API_KEY")
	var provider curator.Completer = &model.OpenAI{BaseURL: base, APIKey: key, Model: name}
	if os.Getenv("AKF_MODEL_PROVIDER") == "anthropic" {
		if base == "" {
			base = "https://api.anthropic.com"
		}
		provider = &model.Anthropic{BaseURL: base, APIKey: key, Model: name, Effort: os.Getenv("AKF_MODEL_EFFORT")}
	}
	var table strings.Builder
	correct := 0
	for _, sc := range evalScenarios() {
		r := newRig(t)
		sc.setup(r)
		r.cur.Provider, r.cur.Clock = provider, nil
		dec, err := r.run()
		if err != nil {
			t.Fatalf("%s: %v", sc.name, err)
		}
		if dec.Decision == sc.want {
			correct++
		}
		fmt.Fprintf(&table, "%-18s want=%-22s got=%-22s stop=%-30s calls=%d tokens=%d\n", sc.name, sc.want, dec.Decision,
			strings.Trim(dec.AbstainReason+":"+dec.ReasonDetail, ":"), dec.Budget.ModelCalls, dec.Budget.Tokens)
	}
	t.Logf("\n%s%d/%d correct", table.String(), correct, len(evalScenarios()))
}
