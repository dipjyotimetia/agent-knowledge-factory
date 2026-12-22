package publication

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/importer"
)

// importInto runs the bulk importer (ADR 0021) over one Markdown file into a
// checkout of files and returns the tree with the generated drafts.
func importInto(t *testing.T, files map[string]string) (map[string]string, []string) {
	t.Helper()
	out, in := t.TempDir(), t.TempDir()
	for name, body := range files {
		path := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(in, "runbook.md"), []byte("# Settlement runbook\n\nThe settlement cutoff is unverified imported text.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := importer.Run(importer.Options{Inputs: []string{in}, OutDir: out, Flags: importer.Assignment{Owner: "payments-team"},
		Now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil || !rep.Valid || !rep.Written || rep.Imported != 1 {
		t.Fatalf("import: %+v %v", rep, err)
	}
	tree := map[string]string{}
	if err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- test temp dir
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(out, path)
		tree[filepath.ToSlash(rel)] = string(raw)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, item := range rep.Items {
		created = append(created, item.Path)
	}
	return tree, created
}

// ADR 0021: a reviewed bulk import of drafts publishes. The drafts carry no
// sources and are not served. Promoting one to stable without grounding it is
// left out of the release like any other ungrounded change.
func TestImportedDraftsPublishAndPromotionNeedsGrounding(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	tree, created := importInto(t, f.forge.Files())
	if len(created) != 1 {
		t.Fatalf("created %v", created)
	}
	path := created[0]
	if !strings.Contains(tree[path], "status: draft") || !strings.Contains(tree[path], importer.KeyImport) {
		t.Fatalf("imported file %q", tree[path])
	}
	head := f.forge.HumanCommit(tree)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("publishing the import: done=%t err=%v", done, err)
	}
	if b := f.baseline(t); b.SHA != head {
		t.Fatalf("active %s, want %s", b.SHA, head)
	}
	uri := "kb://release/" + strings.TrimSuffix(path, ".md")
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, uri, ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("an imported draft is served: %v", err)
	}
	// Promotion to stable without a grounding source is refused.
	files := f.forge.Files()
	files[path] = strings.Replace(files[path], "status: draft", "status: stable", 1)
	promoted := f.forge.HumanCommit(files)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("ungrounded promotion: done=%t err=%v", done, err)
	}
	if got := f.withheld(t, promoted); len(got) != 1 || got[0].Path != path || got[0].Reason != WithheldClaims || got[0].ServedSHA != head {
		t.Fatalf("withheld %+v", got)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, uri, ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("an ungrounded promotion is served: %v", err)
	}
}

// ADR 0021 at bootstrap: imported drafts in the first release need no
// authoritative source, the stable items still do.
func TestImportedDraftsPassBootstrap(t *testing.T) {
	svc, files := heldPublicationService(t)
	tree, _ := importInto(t, files)
	receipt, err := svc.evaluate(t.Context(), operation{}, "", Baseline{}, "", tree)
	if err != nil {
		t.Fatalf("bootstrap with drafts: %q %v", receipt.Reason, err)
	}
	for name, body := range tree {
		if strings.Contains(body, importer.KeyImport) {
			tree[name] = strings.Replace(body, "status: draft", "status: stable", 1)
		}
	}
	if receipt, err := svc.evaluate(t.Context(), operation{}, "", Baseline{}, "", tree); !errors.Is(err, ErrRejected) || receipt.Reason != "claim-evidence" {
		t.Fatalf("stable ungrounded import at bootstrap: %q %v", receipt.Reason, err)
	}
}
