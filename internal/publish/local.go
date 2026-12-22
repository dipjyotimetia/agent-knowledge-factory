package publish

import (
	"context"
	"crypto/sha1" // #nosec G505 -- a 40-hex content name in the shape of a Git object id, not a security digest. Receipts use SHA-256.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// ErrLocalForge means the local forge was asked for something only a Git
// host offers: a pull request, a branch or an unknown revision.
var ErrLocalForge = errors.New("not available with the local knowledge folder")

// LocalRepository is the repository name a local forge reports. It is the
// workspace's knowledge_repo in local mode (ADR 0027).
const LocalRepository = config.LocalKnowledgeRepo

// Local is a read-only forge over a folder on disk (ADR 0027). It lets a
// newcomer publish their own Markdown without a GitHub App: the folder is the
// approved knowledge, and an operator publishes it with kfactory. It opens no
// pull request, so the curator does not run in local mode.
//
// A revision is the SHA-1 of the folder's content (paths and bytes) and of the
// revision seen before it, as a Git commit names its tree and its parent. So
// undoing an edit is a new revision after the edit, not a return to the old
// one, which the publication service would refuse as diverged history. Each
// revision is kept in StateDir, with the order it was seen in, so the service
// can still read a published release's tree after the folder changes, and
// rollback can tell ancestry.
type Local struct {
	Root     string
	StateDir string
	Branch   string
	Limits   config.Forge

	mu sync.Mutex
}

var _ Forge = (*Local)(nil)

func (l *Local) branch() string {
	if l.Branch == "" {
		return "main"
	}
	return l.Branch
}

// Resolve reports the local identity and the folder's current revision.
func (l *Local) Resolve(ctx context.Context) (Identity, string, error) {
	head, err := l.DefaultHead(ctx)
	if err != nil {
		return Identity{}, "", err
	}
	return Identity{Repository: LocalRepository, Installation: LocalRepository, Branch: l.branch()}, head, nil
}

// LocalFromConfig builds the local forge for a workspace in local mode. The
// state folder defaults to .akf-state inside the knowledge folder; a hidden
// folder is never read as knowledge.
func LocalFromConfig(cfg config.Config) (*Local, error) {
	if !cfg.Workspace.Local() {
		return nil, errors.New("workspace.knowledge_dir is not set")
	}
	root, err := filepath.Abs(cfg.Workspace.KnowledgeDir)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("knowledge_dir %s is not a folder", root)
	}
	return &Local{Root: root, StateDir: filepath.Join(root, ".akf-state"), Branch: cfg.Workspace.DefaultBranch, Limits: cfg.Forge}, nil
}

// localTree is one recorded revision: the folder's files and the revision
// that was the head before it, empty for the first.
type localTree struct {
	Parent string            `json:"parent"`
	Files  map[string]string `json:"files"`
}

// DefaultHead reads the folder and returns its revision. A folder that differs
// from the last recorded revision is recorded as a new one.
func (l *Local) DefaultHead(context.Context) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	files, err := l.read()
	if err != nil {
		return "", err
	}
	order, err := l.history()
	if err != nil {
		return "", err
	}
	next := localTree{Files: files}
	if len(order) > 0 {
		next.Parent = order[len(order)-1]
		head, err := l.load(next.Parent)
		if err != nil {
			return "", err
		}
		if maps.Equal(head.Files, files) {
			return next.Parent, nil
		}
	}
	sha := localRevision(next)
	if err := l.record(sha, next); err != nil {
		return "", err
	}
	return sha, nil
}

// Tree returns the files of a revision this forge has seen.
func (l *Local) Tree(_ context.Context, sha string) (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	tree, err := l.load(sha)
	if err != nil {
		return nil, err
	}
	return tree.Files, nil
}

// load reads a recorded revision and checks that its content still has its
// name.
func (l *Local) load(sha string) (localTree, error) {
	if !validSHA(sha) {
		return localTree{}, ErrUnsafeTree
	}
	raw, err := os.ReadFile(filepath.Join(l.StateDir, "trees", sha+".json")) // #nosec G304 -- sha is 40 hex characters, checked above
	if errors.Is(err, fs.ErrNotExist) {
		return localTree{}, fmt.Errorf("revision %s: %w", sha, ErrLocalForge)
	}
	if err != nil {
		return localTree{}, err
	}
	var tree localTree
	if err := json.Unmarshal(raw, &tree); err != nil {
		return localTree{}, fmt.Errorf("revision %s: %w", sha, ErrUnsafeTree)
	}
	if localRevision(tree) != sha {
		return localTree{}, fmt.Errorf("revision %s changed on disk: %w", sha, ErrUnsafeTree)
	}
	return tree, nil
}

// IsAncestor reports whether ancestor was seen before (or is) descendant.
func (l *Local) IsAncestor(_ context.Context, ancestor, descendant string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	order, err := l.history()
	if err != nil {
		return false, err
	}
	a, d := slices.Index(order, ancestor), slices.Index(order, descendant)
	if a < 0 || d < 0 {
		return false, nil
	}
	return a <= d, nil
}

// PullRequest is not available: local mode has no review host.
func (l *Local) PullRequest(context.Context, int) (PullRequest, error) {
	return PullRequest{}, ErrLocalForge
}

// CreatePullRequest is not available: local mode has no review host.
func (l *Local) CreatePullRequest(context.Context, Request) (Result, error) {
	return Result{}, ErrLocalForge
}

// BranchFiles is not available: local mode has no branches.
func (l *Local) BranchFiles(context.Context, string) (map[string]string, error) {
	return nil, ErrLocalForge
}

// read walks Root. Hidden files and folders (such as .git) are skipped.
// A symbolic link, a non-UTF-8 path or file, or a tree over the configured
// limits is refused, as for a Git tree.
func (l *Local) read() (map[string]string, error) {
	limits := l.Limits.Normalized()
	root, err := os.OpenRoot(l.Root)
	if err != nil {
		return nil, fmt.Errorf("knowledge folder: %w", err)
	}
	defer root.Close()
	files := map[string]string{}
	var total int64
	nodes := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		nodes++
		if nodes > limits.MaxTreeNodes {
			return ErrUnsafeTree
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || !utf8.ValidString(p) || path.Clean(p) != p {
			return fmt.Errorf("%s: %w", p, ErrUnsafeTree)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > int64(limits.MaxFileBytes) {
			return fmt.Errorf("%s: %w", p, ErrUnsafeTree)
		}
		total += info.Size()
		if total > limits.MaxTreeBytes {
			return ErrUnsafeTree
		}
		body, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		if !utf8.Valid(body) {
			return fmt.Errorf("%s: %w", p, ErrUnsafeTree)
		}
		files[p] = string(body)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// localRevision names a revision by its parent and content: SHA-1 over the
// parent, then each path and body in path order, length-prefixed so no two
// trees share a name by concatenation.
func localRevision(tree localTree) string {
	h := sha1.New() // #nosec G401 -- see the import comment
	_, _ = fmt.Fprintf(h, "parent:%s\x00", tree.Parent)
	for _, p := range slices.Sorted(maps.Keys(tree.Files)) {
		_, _ = fmt.Fprintf(h, "%d:%s\x00%d:", len(p), p, len(tree.Files[p]))
		_, _ = h.Write([]byte(tree.Files[p]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// record stores a new revision's tree, then appends it to the history. A crash
// between the two leaves a tree no history names, which the next call writes
// again.
func (l *Local) record(sha string, tree localTree) error {
	dir := filepath.Join(l.StateDir, "trees")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	name := filepath.Join(dir, sha+".json")
	raw, err := json.Marshal(tree)
	if err != nil {
		return err
	}
	tmp := name + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, name); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(l.StateDir, "history"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- fixed name under the configured state folder
	if err != nil {
		return err
	}
	if _, err := f.WriteString(sha + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (l *Local) history() ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(l.StateDir, "history")) // #nosec G304 -- fixed name under the configured state folder
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(raw)), nil
}
