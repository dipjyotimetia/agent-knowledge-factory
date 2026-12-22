package publish

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

func writeLocal(t *testing.T, root, name, body string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLocalForgeNamesRevisionsByContentAndKeepsOldTrees(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	writeLocal(t, root, "index.md", "# Index\n")
	writeLocal(t, root, "events/a.md", "alpha\n")
	writeLocal(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	writeLocal(t, root, ".notes.md", "hidden\n")
	forge := &Local{Root: root, StateDir: t.TempDir()}

	identity, first, err := forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if identity.Repository != LocalRepository || identity.Branch != "main" || !validSHA(first) {
		t.Fatalf("identity %+v head %q", identity, first)
	}
	again, err := forge.DefaultHead(ctx)
	if err != nil || again != first {
		t.Fatalf("unchanged folder gave %q, want %q (%v)", again, first, err)
	}
	tree, err := forge.Tree(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != 2 || tree["events/a.md"] != "alpha\n" {
		t.Fatalf("tree %v: hidden files must be skipped", tree)
	}

	writeLocal(t, root, "events/a.md", "alpha, revised\n")
	second, err := forge.DefaultHead(ctx)
	if err != nil || second == first {
		t.Fatalf("edited folder gave %q (%v)", second, err)
	}
	old, err := forge.Tree(ctx, first)
	if err != nil || old["events/a.md"] != "alpha\n" {
		t.Fatalf("the first revision must still read as it was: %v %v", old, err)
	}
	if ok, err := forge.IsAncestor(ctx, first, second); err != nil || !ok {
		t.Fatalf("first before second: %v %v", ok, err)
	}
	if ok, err := forge.IsAncestor(ctx, second, first); err != nil || ok {
		t.Fatalf("second is not before first: %v %v", ok, err)
	}
	// Undoing the edit moves on, as a Git revert does. Naming the old revision
	// again would make the published one a stranger to the head.
	writeLocal(t, root, "events/a.md", "alpha\n")
	third, err := forge.DefaultHead(ctx)
	if err != nil || third == first || third == second {
		t.Fatalf("undoing the edit gave %q (%v)", third, err)
	}
	for _, earlier := range []string{first, second} {
		if ok, err := forge.IsAncestor(ctx, earlier, third); err != nil || !ok {
			t.Fatalf("%s before the undo: %v %v", earlier, ok, err)
		}
		if ok, err := forge.IsAncestor(ctx, third, earlier); err != nil || ok {
			t.Fatalf("the undo is not before %s: %v %v", earlier, ok, err)
		}
	}
	if restored, err := forge.Tree(ctx, third); err != nil || restored["events/a.md"] != "alpha\n" {
		t.Fatalf("the undone tree: %v %v", restored, err)
	}
	if _, err := forge.Tree(ctx, "0123456789012345678901234567890123456789"); !errors.Is(err, ErrLocalForge) {
		t.Fatalf("unknown revision: %v", err)
	}
	if _, err := forge.CreatePullRequest(ctx, Request{}); !errors.Is(err, ErrLocalForge) {
		t.Fatalf("pull request: %v", err)
	}
}

func TestLocalForgeRefusesUnsafeTrees(t *testing.T) {
	ctx := t.Context()
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		writeLocal(t, root, "index.md", "# Index\n")
		if err := os.Symlink("/etc/hostname", filepath.Join(root, "link.md")); err != nil {
			t.Skip(err)
		}
		if _, err := (&Local{Root: root, StateDir: t.TempDir()}).DefaultHead(ctx); !errors.Is(err, ErrUnsafeTree) {
			t.Fatalf("symlink: %v", err)
		}
	})
	t.Run("binary", func(t *testing.T) {
		root := t.TempDir()
		writeLocal(t, root, "blob.md", "\xff\xfe")
		if _, err := (&Local{Root: root, StateDir: t.TempDir()}).DefaultHead(ctx); !errors.Is(err, ErrUnsafeTree) {
			t.Fatalf("non-UTF-8: %v", err)
		}
	})
	t.Run("size", func(t *testing.T) {
		root := t.TempDir()
		writeLocal(t, root, "big.md", "0123456789")
		forge := &Local{Root: root, StateDir: t.TempDir(), Limits: config.Forge{MaxFileBytes: 4}}
		if _, err := forge.DefaultHead(ctx); !errors.Is(err, ErrUnsafeTree) {
			t.Fatalf("oversized file: %v", err)
		}
	})
	t.Run("tampered snapshot", func(t *testing.T) {
		root, state := t.TempDir(), t.TempDir()
		writeLocal(t, root, "index.md", "# Index\n")
		forge := &Local{Root: root, StateDir: state}
		sha, err := forge.DefaultHead(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writeLocal(t, state, filepath.Join("trees", sha+".json"), `{"index.md":"# Changed\n"}`)
		if _, err := forge.Tree(ctx, sha); !errors.Is(err, ErrUnsafeTree) {
			t.Fatalf("tampered snapshot: %v", err)
		}
	})
}
