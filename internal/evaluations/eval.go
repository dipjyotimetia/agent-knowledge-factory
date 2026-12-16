// Package evaluations scores knowledge against golden cases. Golden answers are
// not passed to the curator.
package evaluations

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// Case is one golden task. Answer, ExpectedURI, MustNotContain and Sentinel
// are not curator inputs.
type Case struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Critical       bool   `json:"critical"`
	ExpectsChange  bool   `json:"expects_change"`
	RetrievalQuery string `json:"retrieval_query"`
	Extract        string `json:"extract"`
	Answer         string `json:"answer"`
	// ExpectedURI, when set, is the only document whose text may satisfy the
	// answer. Another page that happens to contain the answer does not count.
	ExpectedURI string `json:"expected_uri,omitempty"`
	// MustNotContain lists text that no returned document may contain, such
	// as a stale value the answer replaced. Any occurrence fails the case.
	MustNotContain []string `json:"must_not_contain,omitempty"`
	Decision       string   `json:"decision"`
	Sentinel       string   `json:"sentinel"`
}

// KindRetrieval is the case kind the release gate scores. Contradiction and
// negative cases are curator decision fixtures: RunDecisions replays them
// against constant inputs, not against a knowledge tree, so they never gate a
// release and do not count toward the suite minimums.
const KindRetrieval = "documentation-gap"

// Suite minimums. Only gate-scored cases count.
const (
	MinScoredCases   = 10
	MinCriticalCases = 3
)

// Scored reports whether the release gate scores the case.
func (c Case) Scored() bool { return c.Kind == KindRetrieval }

// Hit is the text the evaluator is allowed to read from retrieval.
type Hit struct {
	URI  string
	Body string
}

// SearchFunc returns the best published documents for a query.
type SearchFunc func(ctx context.Context, query string) ([]Hit, error)

// Report is one run of the dataset.
type Report struct {
	Passed int
	Failed int
	// CriticalFailures counts the critical cases that failed in this run,
	// whether or not they passed before. It is not a regression count: a
	// regression is a critical case that passed in the baseline report and
	// fails in this one, which needs both reports. The JSON key stays
	// "CriticalRegressions" so stored receipts and evaluation runs decode
	// unchanged.
	CriticalFailures int `json:"CriticalRegressions"`
	Results          []Result
}

// Result is one case.
type Result struct {
	ID       string `json:"id"`
	Critical bool   `json:"critical"`
	Passed   bool   `json:"passed"`
	Detail   string `json:"detail"`
	// URI is the document that satisfied the answer, or that held forbidden
	// text when the case failed on MustNotContain. It names a page, not content.
	URI string `json:"uri,omitempty"`
}

// Load reads the case file.
func Load(path string) ([]Case, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the operator case file, not request input
	if err != nil {
		return nil, err
	}
	var cases []Case
	if err := json.Unmarshal(raw, &cases); err != nil {
		return nil, fmt.Errorf("decode cases: %w", err)
	}
	if err := Validate(cases); err != nil {
		return nil, err
	}
	return cases, nil
}

// Validate checks a case set: unique ids, complete scored cases, and at least
// MinScoredCases gate-scored cases of which MinCriticalCases are critical.
// Decision cases are kept for curator tests but never counted.
func Validate(cases []Case) error {
	ids := map[string]bool{}
	scored, critical := 0, 0
	for _, c := range cases {
		if c.ID == "" || ids[c.ID] {
			return fmt.Errorf("evaluation case id %q is empty or repeated", c.ID)
		}
		ids[c.ID] = true
		if !c.Scored() {
			continue
		}
		if c.RetrievalQuery == "" || c.Answer == "" {
			return fmt.Errorf("evaluation case %s needs retrieval_query and answer", c.ID)
		}
		for _, text := range c.MustNotContain {
			if text == "" || strings.Contains(c.Answer, text) {
				return fmt.Errorf("evaluation case %s: must_not_contain entries must be non-empty and not part of the answer", c.ID)
			}
		}
		scored++
		if c.Critical {
			critical++
		}
	}
	if scored < MinScoredCases || critical < MinCriticalCases {
		return fmt.Errorf("evaluation set has %d scored cases (%d critical), want at least %d (%d critical)",
			scored, critical, MinScoredCases, MinCriticalCases)
	}
	return nil
}

// RunRetrieval scores documentation-gap cases. Decision cases are skipped.
func RunRetrieval(ctx context.Context, cases []Case, search SearchFunc) (Report, error) {
	var report Report
	for _, c := range cases {
		if !c.Scored() {
			continue
		}
		hits, err := search(ctx, c.RetrievalQuery)
		if err != nil {
			return Report{}, err
		}
		passed, got, uri := scoreHits(c, hits)
		result := Result{ID: c.ID, Critical: c.Critical, Passed: passed, Detail: got, URI: uri}
		if !passed && c.Critical {
			report.CriticalFailures++
		}
		if passed {
			report.Passed++
		} else {
			report.Failed++
		}
		report.Results = append(report.Results, result)
	}
	return report, nil
}

// RunDecisions scores contradiction and negative cases with the deterministic curator.
// The golden decision is compared after the call. It is not placed in the request.
// The inputs are constant fixtures, so the result does not depend on any
// knowledge tree: it is a curator regression test, never a release gate.
func RunDecisions(ctx context.Context, cases []Case) (Report, error) {
	var report Report
	for _, c := range cases {
		if c.Scored() {
			continue
		}
		req := decisionRequest(c)
		prop, err := curator.Propose(ctx, req)
		if err != nil {
			return Report{}, err
		}
		passed := prop.Decision == c.Decision
		if passed {
			report.Passed++
		} else {
			report.Failed++
			if c.Critical {
				report.CriticalFailures++
			}
		}
		report.Results = append(report.Results, Result{ID: c.ID, Critical: c.Critical, Passed: passed, Detail: prop.Decision})
	}
	return report, nil
}

// CuratorPrompt is the text a model would see. It must not contain golden answers.
func CuratorPrompt(c Case, evidence []curator.Evidence) string {
	var b strings.Builder
	b.WriteString("Task query: " + c.RetrievalQuery + "\n")
	b.WriteString("Category: " + c.Kind + "\n")
	for _, ev := range evidence {
		b.WriteString(curator.Untrusted(ev.Content))
	}
	return b.String()
}

// ProvesImprovement is true when every targeted case that failed before passes after,
// and at least one targeted case made that move. The targets are explicit case
// links an operator recorded for the gap: no case is chosen by matching the
// words of a gap against an answer (execution replay).
func ProvesImprovement(before, after Report, ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	beforePass := map[string]bool{}
	for _, result := range before.Results {
		beforePass[result.ID] = result.Passed
	}
	afterPass := map[string]bool{}
	for _, result := range after.Results {
		afterPass[result.ID] = result.Passed
	}
	moved := false
	for _, id := range ids {
		was, ok := beforePass[id]
		if !ok {
			return false
		}
		if was {
			continue
		}
		if !afterPass[id] {
			return false
		}
		moved = true
	}
	return moved
}

// scoreHits passes when one of the top-k documents carries the answer, and
// it reports that document's URI. Ranking the right page first is not
// required. With ExpectedURI only that document may carry the answer. With
// MustNotContain, any returned document that holds one of those strings fails
// the case, so a page that names the answer only to forbid it does not pass.
func scoreHits(c Case, hits []Hit) (bool, string, string) {
	for _, hit := range hits {
		for _, text := range c.MustNotContain {
			if strings.Contains(hit.Body, text) {
				return false, "forbidden text returned", hit.URI
			}
		}
	}
	detail := ""
	for _, hit := range hits {
		got := extract(c.Extract, hit.Body)
		if detail == "" {
			detail = got
		}
		if c.ExpectedURI != "" && hit.URI != c.ExpectedURI {
			continue
		}
		if c.Extract == "contains" {
			if strings.Contains(hit.Body, c.Answer) {
				return true, c.Answer, hit.URI
			}
			continue
		}
		if got == c.Answer {
			return true, got, hit.URI
		}
	}
	return false, detail, ""
}

// Regressions counts the cases that passed in before and fail in after,
// split into critical and non-critical. A case that passed in before and is
// missing from after counts as a regression, with its criticality from
// before, as ProvesImprovement treats a missing case as a failure.
func Regressions(before, after Report) (critical, nonCritical int) {
	passed := map[string]bool{}
	for _, r := range before.Results {
		if r.Passed {
			passed[r.ID] = true
		}
	}
	count := func(isCritical bool) {
		if isCritical {
			critical++
		} else {
			nonCritical++
		}
	}
	seen := make(map[string]bool, len(after.Results))
	for _, r := range after.Results {
		seen[r.ID] = true
		if passed[r.ID] && !r.Passed {
			count(r.Critical)
		}
	}
	for _, r := range before.Results {
		if r.Passed && !seen[r.ID] {
			seen[r.ID] = true // a duplicate id in before counts once
			count(r.Critical)
		}
	}
	return critical, nonCritical
}

// Regressed is the release rule over two reports: any critical regression, or
// more non-critical regressions than budget, blocks. A negative budget is 0.
func Regressed(before, after Report, budget int) bool {
	critical, nonCritical := Regressions(before, after)
	return critical > 0 || nonCritical > max(budget, 0)
}

func extract(kind, body string) string {
	if kind != "dedupe-key" {
		return body
	}
	match := dedupeKey.FindStringSubmatch(body)
	if match == nil {
		return ""
	}
	return match[1]
}

var dedupeKey = regexp.MustCompile("deduplicate by `([A-Za-z0-9_]+)`")

func decisionRequest(c Case) curator.Request {
	switch c.ID {
	case "execution-failure":
		return curator.Request{Category: "execution-failure", Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: contractPair("eventId", "eventId"), Files: knowledgeFiles("movementId")}
	case "already-correct":
		return curator.Request{Category: "stale-instruction", Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: contractPair("eventId", "eventId"), Files: knowledgeFiles("eventId")}
	case "secondary-only", "abstain-pii", "unknown-topic", "wiki-vs-schema":
		return curator.Request{Category: "stale-instruction", Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: []curator.Evidence{{
			ID: "wiki", Location: "github://example/wiki.md", Revision: strings.Repeat("a", 40), Digest: "sha256:wiki",
			Classification: "secondary", Content: "deduplicate by `movementId`",
		}}, Files: knowledgeFiles("movementId")}
	default:
		return curator.Request{Category: "contradictory-sources", Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: contractPair("eventId", "movementId"), Files: knowledgeFiles("movementId")}
	}
}

func contractPair(a, b string) []curator.Evidence {
	return []curator.Evidence{
		{ID: "readme-a", Location: "github://acme/contracts/avro/README.md", Revision: strings.Repeat("a", 40), Digest: "sha256:a", Classification: "contract", Content: "deduplicate by `" + a + "`"},
		{ID: "readme-b", Location: "github://acme/contracts/avro/README.md", Revision: strings.Repeat("b", 40), Digest: "sha256:b", Classification: "contract", Content: "deduplicate by `" + b + "`"},
		{ID: "schema", Location: "github://acme/contracts/avro/movement-lifecycle-event.avsc", Revision: strings.Repeat("c", 40), Digest: "sha256:c", Classification: "contract", Content: `"name": "` + a + `"`},
	}
}

func knowledgeFiles(key string) map[string]string {
	return map[string]string{"skills/movement-event-dedupe/SKILL.md": "External consumers must deduplicate by `" + key + "`."}
}
