package curator_test

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// groundFile grounds one hunk against a file that is used as-is, so a test can
// control whether a line sits in the frontmatter.
func groundFile(t *testing.T, file, old, newText string) *curator.Violation {
	t.Helper()
	const content = "# Contract\n\nConsumers deduplicate by `movement_id`.\n"
	const quote = "Consumers deduplicate by `movement_id`."
	ev := curator.Evidence{ID: "e1", Location: "contracts/x.md", Revision: strings.Repeat("a", 40), Digest: curator.DigestOf(content),
		Classification: "contract", Content: content}
	at := strings.Index(content, quote)
	span := curator.EvidenceSpan{SnapshotID: "e1", EvidenceID: "e1", Digest: ev.Digest, StartByte: at, EndByte: at + len(quote),
		QuoteSHA256: curator.Sha256Hex([]byte(quote))}
	claim := curator.Claim{ID: "c1", Claim: "dedupe", EvidenceIDs: []string{"e1"}, Subject: "events", Predicate: "dedupe key",
		Value: "`movement_id`", Scope: "workspace", Spans: []curator.EvidenceSpan{span}}
	files := map[string]string{"concepts/a.md": file}
	edits := []curator.Edit{{Path: "concepts/a.md", Old: old, New: newText, ClaimIDs: []string{"c1"}}}
	return curator.GroundEdits(curator.GroundEnv{Files: files, Evidence: []curator.Evidence{ev}, StrictDigest: true, Limits: curator.DefaultLimits()}, edits, []curator.Claim{claim})
}

// A key-shaped line is structural only inside the frontmatter, and the
// freshness keys are never structural: a body line shaped like a title, or a
// frontmatter verified stamp, needs a cited quote.
func TestGroundEditsKeyShapedLinesNeedFrontmatterAndSafeKeys(t *testing.T) {
	const file = "---\ntitle: Movement\ntype: Concept\n---\n\nSome existing text here.\n"
	// A title line in frontmatter is still free.
	if v := groundFile(t, file, "title: Movement\n", "title: Movement events\n"); v != nil {
		t.Fatalf("a frontmatter title edit was refused: %v", v)
	}
	// The same key-shaped line in the body is prose.
	if v := groundFile(t, file, "Some existing text here.\n", "Some existing text here.\ntitle: Movement events are always safe\n"); v == nil || v.Code != curator.CodeUnsupported {
		t.Fatalf("a body key-shaped line was accepted: %v", v)
	}
	for _, key := range []string{"verified: 2026-01-01", "generated: yes", "status: deprecated", "stale_after: 2099-01-01"} {
		if v := groundFile(t, file, "type: Concept\n", "type: Concept\n"+key+"\n"); v == nil || v.Code != curator.CodeUnsupported {
			t.Fatalf("%q was accepted without a quote: %v", key, v)
		}
	}
}

// The generated stamp may move forward without a quote, never back: an older
// stamp would make stale verifications look current.
func TestGroundEditsGeneratedStampMovesOnlyForward(t *testing.T) {
	const old = "generated: {by: 'agent:extractor', at: \"2026-06-01T00:00:00Z\"}\n"
	const file = "---\ntitle: Movement\n" + old + "---\n\nSome existing text here.\n"
	later := "generated: {by: 'agent:extractor', at: \"2026-07-01T00:00:00Z\"}\n"
	if v := groundFile(t, file, old, later); v != nil {
		t.Fatalf("a forward stamp was refused: %v", v)
	}
	earlier := "generated: {by: 'agent:extractor', at: \"2025-01-01T00:00:00Z\"}\n"
	if v := groundFile(t, file, old, earlier); v == nil || v.Code != curator.CodeUnsupported {
		t.Fatalf("a backward stamp was accepted: %v", v)
	}
}
