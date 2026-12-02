package workflows_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
)

// 28-D: the source-fetch budget is checked before the first request leaves
// the process, not after every source has been fetched.
func Test28DFetchBudgetIsCheckedBeforeAnyRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/children") {
			_, _ = w.Write([]byte(`{"object":"list","results":[{"object":"block","id":"blk","type":"paragraph","has_children":false,"paragraph":{"rich_text":[{"type":"text","plain_text":"x"}]}}],"has_more":false,"next_cursor":null,"type":"block","block":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"page","id":"p","last_edited_time":"2026-11-01T00:00:00Z","archived":false,"in_trash":false,"parent":{"type":"workspace","workspace":true},"properties":{"title":{"type":"title","title":[{"plain_text":"p"}]}}}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	var sources []config.Source
	for _, id := range []string{"a", "b", "c"} {
		sources = append(sources, config.Source{ID: id, Provider: "notion", BaseURL: srv.URL, Paths: []string{"page-" + id}, AllowHosts: []string{host}})
	}
	cfg := config.Config{Dev: true, Sources: sources, Curation: config.Curation{MaxSourceFetches: 2}}
	if _, err := workflows.EvidenceFromConfig(context.Background(), cfg, nil); err == nil || !strings.Contains(err.Error(), "fetch budget") {
		t.Fatalf("over-budget plan: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests left the process before the budget check", hits.Load())
	}
	cfg.Curation.MaxSourceFetches = 6
	got, err := workflows.EvidenceFromConfig(context.Background(), cfg, nil)
	if err != nil || len(got) != 3 || hits.Load() != 6 {
		t.Fatalf("within budget: %d items, %d hits, %v", len(got), hits.Load(), err)
	}
}

// 28-F: no banking rule is enabled by default. A second domain is configured
// with data only.
func Test28FExtractorsComeFromConfiguration(t *testing.T) {
	rules, err := workflows.RulesFromConfig(config.Config{})
	if err != nil || len(rules) != 0 {
		t.Fatalf("default rules = %+v %v", rules, err)
	}
	if _, err = workflows.RulesFromConfig(config.Config{Curation: config.Curation{Rules: []string{"no-such-rule"}}}); err == nil {
		t.Fatal("an unknown rule name was accepted")
	}
	named, err := workflows.RulesFromConfig(config.Config{Curation: config.Curation{Rules: []string{"movement-dedupe-key"}}})
	if err != nil || len(named) != 1 || named[0].SkillSlug != "movement-event-dedupe" {
		t.Fatalf("named rule: %+v %v", named, err)
	}
	for name, bad := range map[string]config.Extractor{
		"no capture group": {ID: "x", EvidencePattern: "retry", KnowledgePattern: "retry (\\d+)"},
		"bad regexp":       {ID: "x", EvidencePattern: "retry (", KnowledgePattern: "retry (\\d+)"},
		"no id":            {EvidencePattern: "(a)", KnowledgePattern: "(a)"},
		"unsafe slug":      {ID: "x", EvidencePattern: "(a)", KnowledgePattern: "(a)", SkillSlug: "../x"},
	} {
		if _, err := workflows.RulesFromConfig(config.Config{Curation: config.Curation{Extractors: []config.Extractor{bad}}}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := `
workspace:
  workspace_id: ops-demo
curation:
  extractors:
    - id: retry-limit
      evidence_pattern: "retries are limited to ` + "`([0-9]+)`" + ` attempts"
      knowledge_pattern: "retries are limited to ` + "`([0-9]+)`" + ` attempts"
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	rules, err = workflows.RulesFromConfig(cfg)
	if err != nil || len(rules) != 1 {
		t.Fatalf("configured rules: %+v %v", rules, err)
	}
	prop, err := curator.Propose(context.Background(), curator.Request{
		Category: "stale-instruction", Summary: "retry limit", Observed: "docs say 5", Expected: "contract says 3", Rules: rules,
		Files: map[string]string{"ops/retries.md": "Note that retries are limited to `5` attempts for the sync job.\n"},
		Evidence: []curator.Evidence{{ID: "contract", Location: "github://acme/ops/contracts/retries.md", Revision: strings.Repeat("a", 40),
			Digest: curator.DigestOf("Clients: retries are limited to `3` attempts.\n"), Classification: "contract", Content: "Clients: retries are limited to `3` attempts.\n"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if prop.Decision != "update" || !strings.Contains(prop.Edits[0].New, "`3`") || strings.Contains(prop.Edits[0].New, "movement") {
		t.Fatalf("second domain through configuration: %+v", prop)
	}
}

func Test28DBudgetFromConfigIsClamped(t *testing.T) {
	b, err := workflows.BudgetFromConfig(config.Config{Curation: config.Curation{MaxModelCalls: 99, MaxSourceFetches: 1000, MaxTokens: 10_000_000,
		MaxToolSteps: 1000, MaxWallTime: "10m", MaxEvidenceBytes: 10 << 20, MaxOutputTokens: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	if b.MaxModelCalls != curator.HardMaxModelCalls || b.MaxSourceFetches != curator.HardMaxSourceFetches || b.MaxTokens != curator.HardMaxTokens ||
		b.MaxToolSteps != curator.HardMaxToolSteps || b.MaxEvidenceBytes != curator.HardMaxEvidenceBytes || b.MaxOutputTokens != curator.HardMaxOutputTokens {
		t.Fatalf("configuration lifted a hard maximum: %+v", b)
	}
	def, err := workflows.BudgetFromConfig(config.Config{})
	if err != nil || def.MaxModelCalls != 4 || def.MaxSourceFetches != 20 || def.MaxTokens != 8000 || def.MaxToolSteps != 10 ||
		def.MaxWall.Minutes() != 2 || def.MaxEvidenceBytes != 64<<10 {
		t.Fatalf("defaults: %+v %v", def, err)
	}
	if _, err = workflows.BudgetFromConfig(config.Config{Curation: config.Curation{MaxWallTime: "forever"}}); err == nil {
		t.Fatal("an invalid wall time was accepted")
	}
}
