package steering

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// fixtureTranscript is a sanitised human/agent exchange. One span carries a
// fake token so the miner must drop it. No customer payload is included.
func fixtureTranscript() []Span {
	return []Span{
		{ID: "a1", RunID: "run-1", Role: "agent", Event: "tool.completed", Text: "I will send the report with the old header."},
		{ID: "h1", RunID: "run-1", Role: "human", Event: "human.corrected", Text: "No, do use this header on the revenue report."},
		{ID: "h2", RunID: "run-1", Role: "human", Event: "human.corrected", Text: "the token ghp_abcdefghijklmnopqrstuvwxyz was on the screen"},
		{ID: "h3", RunID: "run-1", Role: "human", Event: "message", Text: "lgtm"},
	}
}

// mineFirst is the first proposal MineAll returns.
func mineFirst(spans []Span) (Result, bool) {
	all := MineAll(spans)
	if len(all) == 0 {
		return Result{}, false
	}
	return all[0], true
}

func TestMineQuotesTheHumanSpanAndDropsTheSecret(t *testing.T) {
	got, ok := mineFirst(fixtureTranscript())
	if !ok {
		t.Fatal("no proposal")
	}
	if got.Decision != curator.DecisionCreateSkill || !got.NeedsHumanReview {
		t.Fatalf("result = %+v", got)
	}
	if !strings.Contains(got.Body, "use this header") || !strings.Contains(got.Quote, "use this header") {
		t.Fatalf("quote missing: %s", got.Body)
	}
	if strings.Contains(got.Body, "ghp_") || strings.Contains(got.Quote, "ghp_") {
		t.Fatal("secret was copied into the skill")
	}
	if got.Dropped != 1 {
		t.Fatalf("dropped = %d", got.Dropped)
	}
	if !strings.HasPrefix(got.Path, "skills/") || !strings.HasSuffix(got.Path, "/SKILL.md") {
		t.Fatalf("path = %s", got.Path)
	}
	prop := got.Proposal()
	if !curator.SignOffRequired(prop) {
		t.Fatal("steering skill was eligible for auto-merge")
	}
	if len(policy.ScanSecrets("body", got.Body)) > 0 {
		t.Fatal("skill body matches a secret rule")
	}
	report := got.Report("ws-1")
	if err := domain.ValidateReport(report); err != nil {
		t.Fatal(err)
	}
	if report.Suggested == nil || !strings.Contains(report.Suggested.New, "use this header") {
		t.Fatal("gap suggestion dropped the quote")
	}
	if strings.Contains(report.Observed, "ghp_") || strings.Contains(report.Suggested.New, "ghp_") {
		t.Fatal("gap carries the secret")
	}
	again, ok := mineFirst(fixtureTranscript())
	if !ok || again.Report("ws-1").ClientEventID != report.ClientEventID {
		t.Fatal("the same transcript did not stay idempotent")
	}
}

func TestMineIgnoresBareApprovalAndSecretsOnly(t *testing.T) {
	if _, ok := mineFirst([]Span{{ID: "h", Role: "human", Text: "lgtm"}}); ok {
		t.Fatal("a bare approval became a skill")
	}
	if got := MineAll([]Span{{ID: "h", Role: "human", Event: "human.corrected", Text: "use this header ghp_abcdefghijklmnopqrstuvwxyz now"}}); len(got) != 0 {
		t.Fatalf("secret span produced %+v", got)
	}
	if _, ok := mineFirst([]Span{{ID: "a", Role: "agent", Text: "use this header"}}); ok {
		t.Fatal("an agent turn was treated as human steering")
	}
}
