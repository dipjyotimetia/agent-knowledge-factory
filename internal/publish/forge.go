package publish

import (
	"context"
	"crypto/sha1" // #nosec G505 -- GitHub identifies Git objects by SHA-1. Publication receipts use SHA-256.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// ErrStaleBase means the default branch moved past the base a change was
// built on.
var ErrStaleBase = errors.New("forge default head advanced")

// ErrUnsafeTree means a Git tree was truncated or holds a path, mode or blob
// the curator must not read.
var ErrUnsafeTree = errors.New("incomplete or unsafe Git tree")
var shaPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
var curatorBranch = regexp.MustCompile(`^curator/[0-9a-f-]{36}$`)

func validSHA(sha string) bool { return shaPattern.MatchString(sha) }

// Identity is the repository, App installation and default branch a forge
// is bound to.
type Identity struct {
	Repository   string
	Installation string
	Branch       string
}

// PullRequest is a pull request as the forge reports it. State is open or
// closed; MergeSHA is set once it was merged.
type PullRequest struct {
	Result
	BaseSHA  string
	MergeSHA string
	State    string
}

// Forge is a Publisher that can also resolve its identity and default head,
// read a pull request and compare commits.
type Forge interface {
	Publisher
	Resolve(context.Context) (Identity, string, error)
	PullRequest(context.Context, int) (PullRequest, error)
	IsAncestor(context.Context, string, string) (bool, error)
}

// Resolve returns the repository identity and the default branch head.
func (g *GitHub) Resolve(ctx context.Context) (Identity, string, error) {
	branch, err := g.branch()
	if err != nil {
		return Identity{}, "", err
	}
	repo, err := g.getJSON(ctx, http.MethodGet, g.repoPath(""), nil)
	if err != nil {
		return Identity{}, "", err
	}
	name, _ := repo["full_name"].(string)
	if !strings.EqualFold(name, g.Owner+"/"+g.Repo) || repo["default_branch"] != branch || g.Installation == "" {
		return Identity{}, "", errors.New("forge repository, default branch or installation mismatch")
	}
	// An installation token is scoped to the configured installation. Verify
	// the repository is among the repositories accessible to that token.
	if g.Tokens == nil {
		return Identity{}, "", errors.New("forge identity requires a configured GitHub App")
	}
	if err := g.verifyInstallationRepository(ctx, name, repo["id"]); err != nil {
		return Identity{}, "", err
	}
	head, err := g.DefaultHead(ctx)
	if err != nil {
		return Identity{}, "", err
	}
	if !validSHA(head) {
		return Identity{}, "", errors.New("invalid default head")
	}
	return Identity{Repository: strings.ToLower(name), Installation: g.Installation, Branch: branch}, head, nil
}

func (g *GitHub) verifyInstallationRepository(ctx context.Context, name string, id any) error {
	if _, ok := id.(float64); !ok {
		return errors.New("invalid forge repository ID")
	}
	for page := 1; page <= 20; page++ {
		data, err := g.getJSON(ctx, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), nil)
		if err != nil {
			return err
		}
		repositories, ok := data["repositories"].([]any)
		if !ok {
			return errors.New("invalid installation repository list")
		}
		for _, value := range repositories {
			repo, ok := value.(map[string]any)
			if ok && repo["id"] == id && repo["full_name"] == name {
				return nil
			}
		}
		if len(repositories) < 100 {
			break
		}
	}
	return errors.New("repository is outside the configured GitHub App installation")
}

// PullRequest reads one pull request.
func (g *GitHub) PullRequest(ctx context.Context, number int) (PullRequest, error) {
	item, err := g.getJSON(ctx, http.MethodGet, g.repoPath(fmt.Sprintf("/pulls/%d", number)), nil)
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := g.parsePull(item)
	if err != nil {
		return PullRequest{}, err
	}
	if pr.Number != number {
		return PullRequest{}, ErrPRMismatch
	}
	return pr, nil
}

func (g *GitHub) parsePull(item map[string]any) (PullRequest, error) {
	base, _ := nestedString(item, "base", "repo", "full_name")
	head, _ := nestedString(item, "head", "repo", "full_name")
	ref, _ := nestedString(item, "base", "ref")
	branch, err := g.branch()
	if err != nil {
		return PullRequest{}, err
	}
	if !strings.EqualFold(base, g.Owner+"/"+g.Repo) || !strings.EqualFold(head, base) || ref != branch {
		return PullRequest{}, ErrPRMismatch
	}
	headRef, _ := nestedString(item, "head", "ref")
	baseSHA, _ := nestedString(item, "base", "sha")
	pr := PullRequest{Result: pullResult(item, headRef), BaseSHA: baseSHA}
	pr.State, _ = item["state"].(string)
	if merged, _ := item["merged"].(bool); merged {
		pr.MergeSHA, _ = item["merge_commit_sha"].(string)
		if pr.State != "closed" || !validSHA(pr.MergeSHA) {
			return PullRequest{}, errors.New("invalid forge merge identity")
		}
	}
	if pr.Number < 1 || !validSHA(pr.HeadSHA) || !validSHA(baseSHA) || (pr.State != "open" && pr.State != "closed") {
		return PullRequest{}, errors.New("incomplete forge PR")
	}
	return pr, nil
}

// IsAncestor reports whether ancestor is an ancestor of descendant, or the
// same commit.
func (g *GitHub) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if !validSHA(ancestor) || !validSHA(descendant) {
		return false, errors.New("invalid ancestry commits")
	}
	if ancestor == descendant {
		return true, nil
	}
	data, err := g.getJSON(ctx, http.MethodGet, g.repoPath("/compare/"+ancestor+"..."+descendant), nil)
	if err != nil {
		return false, err
	}
	base, _ := nestedString(data, "merge_base_commit", "sha")
	status, _ := data["status"].(string)
	return status == "ahead" && base == ancestor, nil
}

// TreeDigest binds path and bytes independently of map iteration order.
func TreeDigest(files map[string]string) string {
	hash := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		_, _ = fmt.Fprintf(hash, "%d:%s%d:%s", len(name), name, len(files[name]), files[name])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// SafeTreePath reports whether name is a clean, relative repository path
// with no traversal, .git segment or control or separator characters.
func SafeTreePath(name string) bool {
	if name == "" || len(name) > 512 || !utf8.ValidString(name) || path.Clean(name) != name || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\:\x00\r\n") {
		return false
	}
	for segment := range strings.SplitSeq(name, "/") {
		if segment == "." || segment == ".." || strings.EqualFold(segment, ".git") {
			return false
		}
	}
	return true
}

type treeEntry struct {
	Path string
	Mode string
	Type string
	SHA  string
	Size *int
}

func (g *GitHub) treeEntries(ctx context.Context, ref, query string) ([]treeEntry, bool, error) {
	raw, status, header, err := g.requestFull(ctx, http.MethodGet, g.repoPath("/git/trees/"+url.PathEscape(ref)+query), nil)
	if err != nil {
		return nil, false, err
	}
	if status != http.StatusOK {
		return nil, false, g.statusError(http.MethodGet, status, header, raw)
	}
	var tree struct {
		Tree      []treeEntry
		Truncated *bool
	}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, false, err
	}
	if tree.Truncated == nil || tree.Tree == nil {
		return nil, false, ErrUnsafeTree
	}
	return tree.Tree, *tree.Truncated, nil
}

// listedBlob is one file of a verified tree listing.
type listedBlob struct {
	path string
	sha  string
	size int
}

// listTree reads the tree listing and applies every path, mode, depth, node
// and size rule before any content is read. It walks subtrees one by one when
// the recursive listing is truncated. dirs holds every directory path.
func (g *GitHub) listTree(ctx context.Context, ref string, limits config.Forge) ([]listedBlob, map[string]bool, error) {
	entries, truncated, err := g.treeEntries(ctx, ref, "?recursive=1")
	if err != nil {
		return nil, nil, err
	}
	var blobs []listedBlob
	dirs := map[string]bool{}
	seen := map[string]bool{}
	var total int64
	nodes := 0
	var walk func([]treeEntry, string, int) error
	walk = func(list []treeEntry, prefix string, depth int) error {
		if depth > 20 {
			return ErrUnsafeTree
		}
		for _, entry := range list {
			nodes++
			name := prefix + entry.Path
			key := strings.ToLower(name)
			if nodes > limits.MaxTreeNodes || strings.Count(name, "/") > 20 || !SafeTreePath(name) || seen[key] || !validSHA(entry.SHA) || (truncated && strings.Contains(entry.Path, "/")) {
				return ErrUnsafeTree
			}
			seen[key] = true
			if entry.Type == "tree" && entry.Mode == "040000" {
				dirs[name] = true
				if truncated {
					children, partial, err := g.treeEntries(ctx, entry.SHA, "")
					if err != nil {
						return err
					}
					if partial {
						return ErrUnsafeTree
					}
					if err := walk(children, name+"/", depth+1); err != nil {
						return err
					}
				}
				continue
			}
			if entry.Type != "blob" || (entry.Mode != "100644" && entry.Mode != "100755") || entry.Size == nil || *entry.Size < 0 || *entry.Size > limits.MaxFileBytes {
				return ErrUnsafeTree
			}
			total += int64(*entry.Size)
			if total > limits.MaxTreeBytes {
				return ErrUnsafeTree
			}
			blobs = append(blobs, listedBlob{path: name, sha: entry.SHA, size: *entry.Size})
		}
		return nil
	}
	if truncated {
		var partial bool
		entries, partial, err = g.treeEntries(ctx, ref, "")
		if err != nil {
			return nil, nil, err
		}
		if partial {
			return nil, nil, ErrUnsafeTree
		}
	}
	if err := walk(entries, "", 0); err != nil {
		return nil, nil, err
	}
	// A recursive listing names a directory's children by full path. Every
	// file's parent must itself be a listed directory.
	for _, blob := range blobs {
		if dir := path.Dir(blob.path); dir != "." && !dirs[dir] {
			return nil, nil, ErrUnsafeTree
		}
	}
	return blobs, dirs, nil
}

// completeTree reads every file of the tree ref. When commit is the exact
// commit whose tree is ref, the bytes come from one tarball download; every
// file is still checked against its Git blob ID from the listing. Files the
// tarball lacks, or the whole tree when the tarball cannot be read, are
// fetched blob by blob with bounded concurrency and checked the same way.
func (g *GitHub) completeTree(ctx context.Context, ref, commit string) (map[string]string, error) {
	limits := g.limits()
	blobs, dirs, err := g.listTree(ctx, ref, limits)
	if err != nil {
		return nil, err
	}
	files := make(map[string]string, len(blobs))
	if commit != "" && !limits.DisableTarball && len(blobs) > 0 {
		if err := g.tarballFiles(ctx, commit, blobs, dirs, files, limits); err != nil {
			if errors.Is(err, ErrUnsafeTree) || ctx.Err() != nil {
				return nil, err
			}
			// Transport failure: keep what was verified, fetch the rest.
		}
	}
	missing := make([]listedBlob, 0)
	for _, blob := range blobs {
		if _, ok := files[blob.path]; !ok {
			missing = append(missing, blob)
		}
	}
	if err := g.fetchBlobs(ctx, missing, files, limits.BlobConcurrency); err != nil {
		return nil, err
	}
	if len(files) != len(blobs) {
		return nil, ErrUnsafeTree
	}
	return files, nil
}

// fetchBlobs reads blobs with the blob API, at most concurrency at a time.
func (g *GitHub) fetchBlobs(ctx context.Context, blobs []listedBlob, files map[string]string, concurrency int) error {
	if len(blobs) == 0 {
		return nil
	}
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(max(concurrency, 1))
	var mu sync.Mutex
	for _, blob := range blobs {
		group.Go(func() error {
			body, err := g.blob(gctx, blob.sha)
			if err != nil {
				return err
			}
			if !blobMatches(body, blob.sha, blob.size) {
				return ErrUnsafeTree
			}
			mu.Lock()
			files[blob.path] = body
			mu.Unlock()
			return nil
		})
	}
	return group.Wait()
}

// blobMatches recomputes the Git blob ID: SHA-1 of "blob <len>\x00" + content.
func blobMatches(body, sha string, size int) bool {
	if len(body) != size {
		return false
	}
	hash := sha1.New() // #nosec G401 -- Recompute the Git blob ID before comparing with the forge listing.
	_, _ = fmt.Fprintf(hash, "blob %d\x00", len(body))
	_, _ = io.WriteString(hash, body)
	return hex.EncodeToString(hash.Sum(nil)) == sha
}

// Resolve returns the fixture identity and head.
func (m *Memory) Resolve(context.Context) (Identity, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Identity{Repository: "fixture/knowledge", Installation: "fixture", Branch: "main"}, m.head, nil
}

// PullRequest returns a fixture pull request.
func (m *Memory) PullRequest(_ context.Context, number int) (PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pr, ok := m.prs[number]
	if !ok {
		return PullRequest{}, errors.New("fixture PR missing")
	}
	result := PullRequest{Number: number, Branch: pr.branch, HeadSHA: pr.head, BaseSHA: pr.base, MergeSHA: pr.merge, State: "open"}
	if pr.merged {
		result.State = "closed"
	}
	return result, nil
}

// IsAncestor walks the fixture's parent chain.
func (m *Memory) IsAncestor(_ context.Context, ancestor, descendant string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for sha := descendant; sha != ""; sha = m.parents[sha] {
		if sha == ancestor {
			return true, nil
		}
	}
	return false, nil
}
