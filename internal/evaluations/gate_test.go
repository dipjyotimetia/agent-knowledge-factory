package evaluations_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
)

func scoredSuite(n, critical int) []evaluations.Case {
	var cases []evaluations.Case
	for i := range n {
		cases = append(cases, evaluations.Case{ID: fmt.Sprintf("gap-%d", i), Kind: evaluations.KindRetrieval, Critical: i < critical,
			RetrievalQuery: "q", Extract: "contains", Answer: "a"})
	}
	return cases
}

// Only gate-scored cases count toward the suite minimum, and a minimum of
// them must be critical: decision cases cannot pad a weak suite.
func TestValidateCountsOnlyScoredCases(t *testing.T) {
	if err := evaluations.Validate(scoredSuite(evaluations.MinScoredCases, evaluations.MinCriticalCases)); err != nil {
		t.Fatal(err)
	}
	padded := scoredSuite(1, 1)
	for i := range 19 {
		padded = append(padded, evaluations.Case{ID: fmt.Sprintf("decision-%d", i), Kind: "negative", Critical: true, Decision: "abstain"})
	}
	if err := evaluations.Validate(padded); err == nil {
		t.Fatal("one scored case padded with decision cases was accepted")
	}
	if err := evaluations.Validate(scoredSuite(evaluations.MinScoredCases+5, evaluations.MinCriticalCases-1)); err == nil {
		t.Fatal("too few critical cases were accepted")
	}
	dup := scoredSuite(evaluations.MinScoredCases, evaluations.MinCriticalCases)
	dup[1].ID = dup[0].ID
	if err := evaluations.Validate(dup); err == nil {
		t.Fatal("a repeated id was accepted")
	}
	bad := scoredSuite(evaluations.MinScoredCases, evaluations.MinCriticalCases)
	bad[0].MustNotContain = []string{"a"}
	if err := evaluations.Validate(bad); err == nil {
		t.Fatal("a forbidden string inside the answer was accepted")
	}
}

func run(t *testing.T, c evaluations.Case, hits ...evaluations.Hit) evaluations.Result {
	t.Helper()
	report, err := evaluations.RunRetrieval(t.Context(), []evaluations.Case{c}, func(context.Context, string) ([]evaluations.Hit, error) { return hits, nil })
	if err != nil || len(report.Results) != 1 {
		t.Fatalf("%+v %v", report, err)
	}
	return report.Results[0]
}

// A page that names the answer only to forbid it does not pass a case that
// forbids the stale wording, the matched page is reported, and an expected URI
// rejects an answer found on another page.
func TestScoreHitsAssertionsAndMatchedURI(t *testing.T) {
	c := evaluations.Case{ID: "topic", Kind: evaluations.KindRetrieval, RetrievalQuery: "topic", Extract: "contains", Answer: "movement-lifecycle-v1"}
	right := evaluations.Hit{URI: "kb://topic", Body: "Publish to movement-lifecycle-v1."}
	wrong := evaluations.Hit{URI: "kb://old", Body: "Do NOT use movement-lifecycle-v1; use movement-v0."}
	if r := run(t, c, wrong, right); !r.Passed || r.URI != "kb://old" {
		t.Fatalf("plain contains: %+v", r)
	}
	c.ExpectedURI = "kb://topic"
	if r := run(t, c, wrong, right); !r.Passed || r.URI != "kb://topic" {
		t.Fatalf("expected uri: %+v", r)
	}
	if r := run(t, c, wrong); r.Passed {
		t.Fatalf("an answer on another page passed: %+v", r)
	}
	c.ExpectedURI = ""
	c.MustNotContain = []string{"Do NOT use movement-lifecycle-v1"}
	if r := run(t, c, right, wrong); r.Passed || r.URI != "kb://old" || !strings.Contains(r.Detail, "forbidden") {
		t.Fatalf("must not contain: %+v", r)
	}
	if r := run(t, c, right); !r.Passed {
		t.Fatalf("clean page failed: %+v", r)
	}
}

func TestRegressedBlocksCriticalAndOverBudget(t *testing.T) {
	before := evaluations.Report{Results: []evaluations.Result{
		{ID: "c", Critical: true, Passed: true}, {ID: "n1", Passed: true}, {ID: "n2", Passed: true}, {ID: "f", Passed: false},
	}}
	after := evaluations.Report{Results: []evaluations.Result{
		{ID: "c", Critical: true, Passed: true}, {ID: "n1", Passed: false}, {ID: "n2", Passed: true}, {ID: "f", Passed: false},
	}}
	if !evaluations.Regressed(before, after, 0) {
		t.Fatal("a non-critical regression passed the default budget")
	}
	if evaluations.Regressed(before, after, 1) {
		t.Fatal("a regression within the budget blocked")
	}
	after.Results[2].Passed = false
	if !evaluations.Regressed(before, after, 1) {
		t.Fatal("two regressions passed a budget of one")
	}
	after.Results[1].Passed, after.Results[2].Passed, after.Results[0].Passed = true, true, false
	if !evaluations.Regressed(before, after, 100) {
		t.Fatal("a critical regression passed")
	}
	if critical, non := evaluations.Regressions(before, after); critical != 1 || non != 0 {
		t.Fatalf("regressions = %d %d", critical, non)
	}
}

// A case that passed before and is missing after is a regression, as
// ProvesImprovement treats a missing case as a failure.
func TestRegressionsCountsAPassingCaseMissingFromAfter(t *testing.T) {
	before := evaluations.Report{Results: []evaluations.Result{
		{ID: "c", Critical: true, Passed: true}, {ID: "n", Passed: true}, {ID: "f", Passed: false}, {ID: "kept", Passed: true},
	}}
	for _, tc := range []struct {
		name          string
		after         []evaluations.Result
		critical, non int
	}{
		{"all present", []evaluations.Result{{ID: "c", Critical: true, Passed: true}, {ID: "n", Passed: true}, {ID: "f"}, {ID: "kept", Passed: true}}, 0, 0},
		{"critical missing", []evaluations.Result{{ID: "n", Passed: true}, {ID: "f"}, {ID: "kept", Passed: true}}, 1, 0},
		{"non-critical missing", []evaluations.Result{{ID: "c", Critical: true, Passed: true}, {ID: "f"}, {ID: "kept", Passed: true}}, 0, 1},
		{"failing case missing", []evaluations.Result{{ID: "c", Critical: true, Passed: true}, {ID: "n", Passed: true}, {ID: "kept", Passed: true}}, 0, 0},
		{"empty after", nil, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			critical, non := evaluations.Regressions(before, evaluations.Report{Results: tc.after})
			if critical != tc.critical || non != tc.non {
				t.Fatalf("regressions = %d %d, want %d %d", critical, non, tc.critical, tc.non)
			}
		})
	}
	if !evaluations.Regressed(before, evaluations.Report{}, 100) {
		t.Fatal("an empty after report passed the gate")
	}
}
