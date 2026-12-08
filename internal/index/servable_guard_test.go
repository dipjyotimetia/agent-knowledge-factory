package index

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// knowledgeItemReaders are the files outside internal/index that may name
// knowledge_items directly. Each one either writes or deletes rows, maps a
// path to a URI without reading text, or is operator-only governance that must
// see items a reader would not be served. Anything that reads item text for an
// agent, the curator or a model goes through this package (servable.go), so it
// asks the same stop-serving question as search and get (ADR 0023). Adding a
// file here needs the same justification in review.
var knowledgeItemReaders = map[string]string{
	"internal/erasure/erasure.go":                  "operator erasure: finds every release that still quotes an erased term",
	"internal/feedback/capture.go":                 "maps a reported path to its URI; reads no text",
	"internal/governance/list.go":                  "operator governance listing and metrics, including items no longer served",
	"internal/governance/schedule.go":              "records lifecycle instants for audit; reads no text",
	"internal/governance/withdraw.go":              "operator withdrawal: digests the text being withdrawn",
	"internal/metrics/telemetry/instruments.go":    "a table name label",
	"internal/publication/store.go":                "installs and removes release rows",
	"internal/sources/links.go":                    "records source links at install; reads no text",
	"internal/storage/postgres/db.go":              "grants",
	"internal/storage/postgres/retain.go":          "retention deletes",
	"internal/storage/postgres/retain_releases.go": "release pruning deletes",
}

func TestOnlyAllowlistedFilesReadKnowledgeItemsDirectly(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	for _, dir := range []string{"internal", "cmd", "sdk"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "internal/index/") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if strings.Contains(string(body), "knowledge_items") {
				found = append(found, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(found)
	seen := map[string]bool{}
	for _, f := range found {
		seen[f] = true
		if _, ok := knowledgeItemReaders[f]; !ok {
			t.Errorf("%s names knowledge_items: read items through internal/index (servable.go) so the stop-serving checks apply, or add it to knowledgeItemReaders with a reason", f)
		}
	}
	for f := range knowledgeItemReaders {
		if !seen[f] {
			t.Errorf("%s is allowlisted but no longer names knowledge_items: remove it from knowledgeItemReaders", f)
		}
	}
}
