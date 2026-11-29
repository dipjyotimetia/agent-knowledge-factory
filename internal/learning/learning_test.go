package learning_test

import (
	"fmt"
	"sort"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
)

const ws = "learning-pure"

type found struct {
	learning.Group
	learning.Evaluation
}

// replay runs every detector over a scenario without a database and returns
// the candidates it would hold, in signature order.
func replay(t *testing.T, s learningtest.Scenario) []found {
	t.Helper()
	var signals []learning.Signal
	for _, r := range s.Runs {
		sum, events := r.Stored(ws, s.Name+"-")
		signals = append(signals, learning.DetectAll(learning.DefaultDetectors(), learning.NewRun(sum, events))...)
	}
	var out []found
	for _, g := range learning.GroupBySignature(signals) {
		threshold := learning.DefaultKinds()[g.Kind].Threshold
		out = append(out, found{g, learning.Evaluate(g.Severity, g.Signals, threshold, 1)})
	}
	return out
}

func status(f found) string {
	if f.Eligible {
		return "eligible"
	}
	return "observed"
}

// TestFixtureReplayMatchesExpectations is the "done" criterion in pure form:
// every deterministic scenario yields exactly the expected hypotheses and
// abstains on infrastructure and unknown failures.
func TestFixtureReplayMatchesExpectations(t *testing.T) {
	for _, s := range learningtest.Scenarios() {
		t.Run(s.Name, func(t *testing.T) {
			got := replay(t, s)
			if len(got) != len(s.Want) {
				t.Fatalf("candidates = %d, want %d: %+v", len(got), len(s.Want), got)
			}
			for _, w := range s.Want {
				var match *found
				for i := range got {
					g := got[i]
					if string(g.Kind) == w.Kind && string(g.Reason) == w.Reason && g.Entity == w.Entity &&
						g.Release == w.Release && g.TaskKind == w.Task {
						match = &got[i]
					}
				}
				if match == nil {
					t.Fatalf("missing candidate %+v in %+v", w, got)
				}
				if status(*match) != w.Status || match.DistinctRuns != w.Distinct {
					t.Fatalf("%+v: status=%s distinct=%d, want %s/%d", w, status(*match), match.DistinctRuns, w.Status, w.Distinct)
				}
				for _, reason := range w.Reasons {
					if !contains(match.Reasons, reason) {
						t.Fatalf("%+v: reasons %v lack %s", w, match.Reasons, reason)
					}
				}
			}
		})
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// Test27ASignatureIsStableAndRunIndependent: the signature does not depend on
// run IDs, actors or events, and does depend on every scoping field.
func Test27ASignatureIsStableAndRunIndependent(t *testing.T) {
	a := replay(t, learningtest.Named("three-stale-refs"))
	b := replay(t, learningtest.Named("retried-run-plus-two"))
	if len(a) != 1 || len(b) != 1 || a[0].Signature != b[0].Signature {
		t.Fatalf("same hypothesis has different signatures: %v vs %v", a, b)
	}
	base := learning.Signature(learning.KindRecurringFailure, "task", learning.ReasonStaleRef, "kb://a/b", "3f2a9c1")
	for name, other := range map[string]string{
		"kind":    learning.Signature(learning.KindRetrievalMiss, "task", learning.ReasonStaleRef, "kb://a/b", "3f2a9c1"),
		"task":    learning.Signature(learning.KindRecurringFailure, "task2", learning.ReasonStaleRef, "kb://a/b", "3f2a9c1"),
		"reason":  learning.Signature(learning.KindRecurringFailure, "task", learning.ReasonCheckFailed, "kb://a/b", "3f2a9c1"),
		"entity":  learning.Signature(learning.KindRecurringFailure, "task", learning.ReasonStaleRef, "kb://a/c", "3f2a9c1"),
		"release": learning.Signature(learning.KindRecurringFailure, "task", learning.ReasonStaleRef, "kb://a/b", "4f2a9c1"),
	} {
		if other == base {
			t.Fatalf("signature ignores %s", name)
		}
	}
	family := func(task, entity string) string {
		return learning.Family(learning.KindRecurringFailure, task, learning.ReasonStaleRef, entity)
	}
	first, again := family("task", "kb://a/b"), family("task", "kb://a/b")
	if first != again || first == family("task", "kb://a/c") || first == family("task2", "kb://a/b") {
		t.Fatal("family is not stable or ignores its scope")
	}
	// The family ignores the release, so two releases of one hypothesis share it.
	if learning.Family(learning.KindRecurringFailure, "task", learning.ReasonStaleRef, "kb://a/b") == base {
		t.Fatal("family equals the release-bound signature")
	}
}

// Test27BErrorCodeClassification: infrastructure tokens win, and matching is on
// whole tokens, so an unrelated code is not swept into a class.
func Test27BErrorCodeClassification(t *testing.T) {
	cases := map[string]learning.CodeClass{
		"tool_timeout": learning.CodeInfra, "AUTH_FAILED": learning.CodeInfra, "rate_limit_exceeded": learning.CodeInfra,
		"http_503": learning.CodeInfra, "dns-failure": learning.CodeInfra, "env.outage": learning.CodeInfra,
		"stale_cache_timeout": learning.CodeInfra, "no_results_timeout": learning.CodeInfra,
		"no_results": learning.CodeRetrievalEmpty, "empty_result": learning.CodeRetrievalEmpty, "retrieval_miss": learning.CodeRetrievalEmpty,
		"knowledge_stale": learning.CodeKnowledge, "outdated_policy": learning.CodeKnowledge,
		"wrong_procedure": learning.CodeKnowledge, "incorrect_guidance": learning.CodeKnowledge,
		"E_INTERNAL_1234": learning.CodeUnknown, "": learning.CodeUnknown, "bad_request": learning.CodeUnknown,
		"authored_note": learning.CodeUnknown, "staleness_metric": learning.CodeUnknown, "ratelike": learning.CodeUnknown,
	}
	for code, want := range cases {
		if got := learning.ClassifyErrorCode(code); got != want {
			t.Errorf("ClassifyErrorCode(%q) = %d, want %d", code, got, want)
		}
	}
}

// Test27BNoKnowledgeSignalIsNeverEligible: whatever the run counts, signals
// that are not knowledge signals never produce a candidate.
func Test27BNoKnowledgeSignalIsNeverEligible(t *testing.T) {
	for _, name := range []string{"infrastructure-only", "unknown-failures", "in-progress-runs"} {
		if got := replay(t, learningtest.Named(name)); len(got) != 0 {
			t.Fatalf("%s produced candidates: %+v", name, got)
		}
	}
	// Reasons for metrics: infrastructure and unknown stay classified as such.
	r := learningtest.Named("infrastructure-only").Runs[0]
	sum, events := r.Stored(ws, "x-")
	if got := learning.RunReasons(learning.NewRun(sum, events)); len(got) != 1 || got[0] != learning.ReasonToolInfra {
		t.Fatalf("reasons = %v", got)
	}
	u := learningtest.Named("unknown-failures").Runs[0]
	sum, events = u.Stored(ws, "x-")
	if got := learning.RunReasons(learning.NewRun(sum, events)); len(got) != 1 || got[0] != learning.ReasonOutcomeUnknown {
		t.Fatalf("reasons = %v", got)
	}
}

// Test27ACorrectionTextIsNeverReadByDetectors: NewRun strips the text, so a
// detector cannot copy it into a signal.
func Test27ACorrectionTextIsNeverReadByDetectors(t *testing.T) {
	r := learningtest.Named("two-corrections").Runs[0]
	sum, events := r.Stored(ws, "x-")
	sawText := false
	for _, ev := range events {
		sawText = sawText || ev.CorrectionText != ""
	}
	if !sawText {
		t.Fatal("fixture has no correction text to strip")
	}
	run := learning.NewRun(sum, events)
	for _, ev := range run.Events {
		if ev.CorrectionText != "" {
			t.Fatal("NewRun kept correction text")
		}
	}
	for _, ev := range events {
		if ev.Type == experience.TypeHumanCorrected && ev.CorrectionText == "" {
			t.Fatal("NewRun mutated its input")
		}
	}
}

// TestScoreIsDeterministic checks the documented formula and tie order input.
func TestScoreIsDeterministic(t *testing.T) {
	cases := []struct {
		runs int
		sev  learning.Severity
		corr int
		want int
	}{
		{3, learning.SeverityMedium, 0, 40}, {3, learning.SeverityHigh, 0, 50}, {2, learning.SeverityLow, 2, 30},
		{9, learning.SeverityHigh, 1, 80}, {5, learning.SeverityHigh, 0, 70}, {0, learning.SeverityLow, 0, 0},
	}
	for _, c := range cases {
		if got := learning.Score(c.runs, c.sev, c.corr); got != c.want {
			t.Errorf("Score(%d,%s,%d) = %d, want %d", c.runs, c.sev, c.corr, got, c.want)
		}
	}
}

// TestEvaluateRequiresDistinctActors keeps one actor from reaching the
// threshold alone when a workspace asks for more.
func TestEvaluateRequiresDistinctActors(t *testing.T) {
	sigs := make([]learning.Signal, 3)
	for i := range sigs {
		sigs[i] = learning.Signal{RunID: fmt.Sprintf("r%d", i), ActorID: "one", Counted: true, Reason: learning.ReasonStaleRef}
	}
	if ev := learning.Evaluate(learning.SeverityHigh, sigs, 3, 1); !ev.Eligible {
		t.Fatalf("one actor, min 1: %+v", ev)
	}
	ev := learning.Evaluate(learning.SeverityHigh, sigs, 3, 2)
	if ev.Eligible || !contains(ev.Reasons, string(learning.ReasonFewActors)) {
		t.Fatalf("one actor, min 2: %+v", ev)
	}
}

// TestGroupOrderIsDeterministic: grouping does not depend on map order.
func TestGroupOrderIsDeterministic(t *testing.T) {
	s := learningtest.Named("two-entities")
	first := replay(t, s)
	for range 20 {
		again := replay(t, s)
		if len(again) != len(first) {
			t.Fatal("length changed")
		}
		for i := range again {
			if again[i].Signature != first[i].Signature {
				t.Fatal("order changed")
			}
		}
	}
	sigs := make([]string, len(first))
	for i, f := range first {
		sigs[i] = f.Signature
	}
	if !sort.StringsAreSorted(sigs) {
		t.Fatal("not signature ordered")
	}
}
