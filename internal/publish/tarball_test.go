package publish

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

func gitBlobID(body string) string {
	sum := sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(body), body))
	return hex.EncodeToString(sum[:])
}

type tarEntry struct {
	name     string
	typeflag byte
	body     string
	link     string
}

// fakeTreeForge serves one commit's tree listing, blobs and tarball.
type fakeTreeForge struct {
	commit, tree string
	files        map[string]string
	truncated    bool
	// tarball builds the archive entries; nil serves 404.
	tarball func(root string) []tarEntry
	// tarballStatus overrides a 200 when not zero.
	tarballStatus int
	// blobOverride replaces a blob API answer.
	blobOverride map[string]string

	mu       sync.Mutex
	requests map[string]int
}

func newFakeTreeForge(files map[string]string) *fakeTreeForge {
	f := &fakeTreeForge{commit: strings.Repeat("a", 40), tree: strings.Repeat("b", 40), files: files, requests: map[string]int{}}
	f.tarball = f.goodArchive
	return f
}

func (f *fakeTreeForge) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[kind]
}

func (f *fakeTreeForge) dirs() []string {
	set := map[string]bool{}
	for name := range f.files {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			set[dir] = true
		}
	}
	out := make([]string, 0, len(set))
	for dir := range set {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

// goodArchive is what git archive writes: a global header with the commit,
// the root directory, then directories and files.
func (f *fakeTreeForge) goodArchive(root string) []tarEntry {
	entries := []tarEntry{{name: root + "/", typeflag: tar.TypeDir}}
	for _, dir := range f.dirs() {
		entries = append(entries, tarEntry{name: root + "/" + dir + "/", typeflag: tar.TypeDir})
	}
	names := make([]string, 0, len(f.files))
	for name := range f.files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entries = append(entries, tarEntry{name: root + "/" + name, typeflag: tar.TypeReg, body: f.files[name]})
	}
	return entries
}

func (f *fakeTreeForge) listing(prefix string) []map[string]any {
	var out []map[string]any
	for _, dir := range f.dirs() {
		if !strings.HasPrefix(dir, prefix) || (f.truncated && strings.Contains(strings.TrimPrefix(dir, prefix), "/")) {
			continue
		}
		out = append(out, map[string]any{"path": strings.TrimPrefix(dir, prefix), "type": "tree", "mode": "040000", "sha": dirSHA(dir)})
	}
	for name, body := range f.files {
		if !strings.HasPrefix(name, prefix) || (f.truncated && strings.Contains(strings.TrimPrefix(name, prefix), "/")) {
			continue
		}
		out = append(out, map[string]any{"path": strings.TrimPrefix(name, prefix), "type": "blob", "mode": "100644", "sha": gitBlobID(body), "size": len(body)})
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

func dirSHA(dir string) string {
	sum := sha1.Sum([]byte("dir:" + dir))
	return hex.EncodeToString(sum[:])
}

func (f *fakeTreeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	base := "/repos/fixture/knowledge"
	p := r.URL.Path
	f.mu.Lock()
	switch {
	case strings.HasPrefix(p, base+"/git/blobs/"):
		f.requests["blob"]++
	case strings.HasPrefix(p, base+"/tarball/"):
		f.requests["tarball"]++
	case strings.HasPrefix(p, base+"/git/trees/"):
		f.requests["tree"]++
	case strings.HasPrefix(p, base+"/git/commits/"):
		f.requests["commit"]++
	}
	f.mu.Unlock()
	switch {
	case p == base+"/git/commits/"+f.commit:
		write(map[string]any{"tree": map[string]string{"sha": f.tree}})
	case p == base+"/git/trees/"+f.tree:
		if f.truncated && r.URL.Query().Has("recursive") {
			write(map[string]any{"truncated": true, "tree": []any{}})
			return
		}
		prefix := ""
		write(map[string]any{"truncated": false, "tree": f.listingFor(prefix, r.URL.Query().Has("recursive"))})
	case strings.HasPrefix(p, base+"/git/trees/"):
		sha := strings.TrimPrefix(p, base+"/git/trees/")
		for _, dir := range f.dirs() {
			if dirSHA(dir) == sha {
				write(map[string]any{"truncated": false, "tree": f.listingFor(dir+"/", false)})
				return
			}
		}
		http.NotFound(w, r)
	case strings.HasPrefix(p, base+"/git/blobs/"):
		sha := strings.TrimPrefix(p, base+"/git/blobs/")
		for _, body := range f.files {
			if gitBlobID(body) == sha {
				if override, ok := f.blobOverride[sha]; ok {
					body = override
				}
				write(map[string]string{"sha": sha, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(body))})
				return
			}
		}
		http.NotFound(w, r)
	case p == base+"/tarball/"+f.commit:
		if f.tarballStatus != 0 {
			w.WriteHeader(f.tarballStatus)
			return
		}
		if f.tarball == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-gzip")
		_, _ = w.Write(buildArchive(f.commit, f.tarball("fixture-knowledge-"+f.commit[:7])))
	default:
		http.NotFound(w, r)
	}
}

// listingFor answers a recursive listing with full paths, or one level.
func (f *fakeTreeForge) listingFor(prefix string, recursive bool) []map[string]any {
	if recursive {
		return f.listing("")
	}
	saved := f.truncated
	f.truncated = true
	defer func() { f.truncated = saved }()
	return f.listing(prefix)
}

func buildArchive(commit string, entries []tarEntry) []byte {
	var raw bytes.Buffer
	zw := gzip.NewWriter(&raw)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": commit}})
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o644, Linkname: e.link, ModTime: time.Unix(0, 0)}
		if e.typeflag == tar.TypeDir {
			h.Mode = 0o755
		}
		if e.typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			panic(err)
		}
		if e.typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	_ = tw.Close()
	_ = zw.Close()
	return raw.Bytes()
}

func corpus() map[string]string {
	return map[string]string{
		"README.md":           "# knowledge\n",
		"notes/alpha.md":      "alpha body\n",
		"notes/deep/beta.md":  "beta body\n",
		"skills/x/SKILL.md":   "---\nname: x\n---\n",
		"notes/deep/empty.md": "",
	}
}

func treeClient(t *testing.T, f *fakeTreeForge) *GitHub {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	return &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", HTTP: server.Client(),
		sleep: func(context.Context, time.Duration) error { return nil }}
}

func TestTreeFromTarballVerifiesEveryBlobWithOneDownload(t *testing.T) {
	f := newFakeTreeForge(corpus())
	files, err := treeClient(t, f).Tree(t.Context(), f.commit)
	if err != nil {
		t.Fatal(err)
	}
	if TreeDigest(files) != TreeDigest(f.files) {
		t.Fatalf("tree = %v", files)
	}
	if f.count("blob") != 0 || f.count("tarball") != 1 {
		t.Fatalf("blob=%d tarball=%d", f.count("blob"), f.count("tarball"))
	}
}

func TestTreeTruncatedListingWalksSubtreesAndUsesTarball(t *testing.T) {
	f := newFakeTreeForge(corpus())
	f.truncated = true
	files, err := treeClient(t, f).Tree(t.Context(), f.commit)
	if err != nil || TreeDigest(files) != TreeDigest(f.files) {
		t.Fatalf("tree = %v %v", files, err)
	}
	if f.count("blob") != 0 || f.count("tree") < 4 {
		t.Fatalf("blob=%d tree=%d", f.count("blob"), f.count("tree"))
	}
}

func TestTreeTamperedTarballBlobIsNeverAccepted(t *testing.T) {
	f := newFakeTreeForge(corpus())
	f.tarball = func(root string) []tarEntry {
		entries := f.goodArchive(root)
		for i := range entries {
			if strings.HasSuffix(entries[i].name, "/notes/alpha.md") {
				entries[i].body = "ALPHA BODY\n" // same length, different bytes
			}
		}
		return entries
	}
	client := treeClient(t, f)
	files, err := client.Tree(t.Context(), f.commit)
	if err != nil || files["notes/alpha.md"] != "alpha body\n" {
		t.Fatalf("tampered bytes accepted or refetch failed: %q %v", files["notes/alpha.md"], err)
	}
	if f.count("blob") != 1 {
		t.Fatalf("blob refetches = %d", f.count("blob"))
	}
	// The blob API answer is checked too. A new client, because one keeps the
	// tree it already verified.
	client = treeClient(t, f)
	f.blobOverride = map[string]string{gitBlobID("alpha body\n"): "ALPHA BODY\n"}
	if _, err := client.Tree(t.Context(), f.commit); !errors.Is(err, ErrUnsafeTree) {
		t.Fatalf("tampered blob accepted: %v", err)
	}
}

func TestTreeRejectsUnsafeTarballEntries(t *testing.T) {
	cases := map[string]func(root string, good []tarEntry) []tarEntry{
		"symlink": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/notes/link.md", typeflag: tar.TypeSymlink, link: "../../etc/passwd"})
		},
		"hardlink": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/notes/hard.md", typeflag: tar.TypeLink, link: root + "/README.md"})
		},
		"device": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/notes/dev", typeflag: tar.TypeChar})
		},
		"traversal": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/../escape.md", typeflag: tar.TypeReg, body: "x"})
		},
		"absolute": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: "/etc/cron.d/x", typeflag: tar.TypeReg, body: "x"})
		},
		"outside root": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: "other/README.md", typeflag: tar.TypeReg, body: "x"})
		},
		"unlisted file": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/notes/extra.md", typeflag: tar.TypeReg, body: "x"})
		},
		"unlisted dir": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/hidden/", typeflag: tar.TypeDir})
		},
		"case collision": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/readme.md", typeflag: tar.TypeReg, body: "# knowledge\n"})
		},
		"duplicate": func(root string, good []tarEntry) []tarEntry {
			return append(good, tarEntry{name: root + "/README.md", typeflag: tar.TypeReg, body: "# knowledge\n"})
		},
		"no root dir": func(root string, good []tarEntry) []tarEntry {
			return good[1:]
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeTreeForge(corpus())
			f.tarball = func(root string) []tarEntry { return mutate(root, f.goodArchive(root)) }
			if files, err := treeClient(t, f).Tree(t.Context(), f.commit); !errors.Is(err, ErrUnsafeTree) {
				t.Fatalf("accepted: %v %v", files, err)
			}
		})
	}
}

func TestTreeWrongCommitInArchiveRejected(t *testing.T) {
	f := newFakeTreeForge(corpus())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tarball/") {
			_, _ = w.Write(buildArchive(strings.Repeat("e", 40), f.goodArchive("root")))
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer server.Close()
	client := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", HTTP: server.Client()}
	if _, err := client.Tree(t.Context(), f.commit); !errors.Is(err, ErrUnsafeTree) {
		t.Fatalf("archive of another commit accepted: %v", err)
	}
}

func TestTreeFallsBackToBoundedBlobReads(t *testing.T) {
	for name, setup := range map[string]func(*fakeTreeForge){
		"missing":  func(f *fakeTreeForge) { f.tarball = nil },
		"5xx":      func(f *fakeTreeForge) { f.tarballStatus = http.StatusBadGateway },
		"corrupt":  func(f *fakeTreeForge) { f.tarballStatus = 0; f.tarball = func(string) []tarEntry { return nil } },
		"disabled": func(f *fakeTreeForge) {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTreeForge(corpus())
			setup(f)
			client := treeClient(t, f)
			if name == "disabled" {
				client.Limits.DisableTarball = true
			}
			files, err := client.Tree(t.Context(), f.commit)
			if err != nil || TreeDigest(files) != TreeDigest(f.files) {
				t.Fatalf("fallback tree = %v %v", files, err)
			}
			if f.count("blob") != len(f.files) {
				t.Fatalf("blob reads = %d", f.count("blob"))
			}
		})
	}
}

func TestTreeArchiveSizeCapFallsBack(t *testing.T) {
	f := newFakeTreeForge(map[string]string{"a.md": "small"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tarball/") {
			// A gzip bomb of zero blocks well past the cap.
			var raw bytes.Buffer
			zw := gzip.NewWriter(&raw)
			_, _ = zw.Write(make([]byte, 8<<20))
			_ = zw.Close()
			_, _ = w.Write(raw.Bytes())
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer server.Close()
	client := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", HTTP: server.Client(), Limits: config.Forge{MaxTreeBytes: 1024}}
	files, err := client.Tree(t.Context(), f.commit)
	if err != nil || files["a.md"] != "small" || f.count("blob") != 1 {
		t.Fatalf("tree=%v err=%v blobs=%d", files, err, f.count("blob"))
	}
}

func TestTreeCapsAreConfigurable(t *testing.T) {
	f := newFakeTreeForge(corpus())
	for name, limits := range map[string]config.Forge{
		"nodes": {MaxTreeNodes: 3},
		"total": {MaxTreeBytes: 10},
		"file":  {MaxFileBytes: 8},
	} {
		client := treeClient(t, f)
		client.Limits = limits
		if _, err := client.Tree(t.Context(), f.commit); !errors.Is(err, ErrUnsafeTree) {
			t.Fatalf("%s cap not applied: %v", name, err)
		}
	}
	// The old fixed 4000-node cap no longer applies by default.
	big := map[string]string{}
	for i := range 4500 {
		big[fmt.Sprintf("n/%04d.md", i)] = fmt.Sprintf("body %d\n", i)
	}
	large := newFakeTreeForge(big)
	files, err := treeClient(t, large).Tree(t.Context(), large.commit)
	if err != nil || len(files) != len(big) || large.count("blob") != 0 {
		t.Fatalf("large tree: %d files, %v, blobs=%d", len(files), err, large.count("blob"))
	}
}

func TestTreeCacheReadsEachTreeOncePerRun(t *testing.T) {
	f := newFakeTreeForge(corpus())
	client := treeClient(t, f)
	ctx := WithTreeCache(t.Context())
	first, err := client.Tree(ctx, f.commit)
	if err != nil {
		t.Fatal(err)
	}
	first["README.md"] = "edited by a caller"
	second, err := client.Tree(ctx, f.commit)
	if err != nil || second["README.md"] != "# knowledge\n" {
		t.Fatalf("cache returned caller edits or failed: %q %v", second["README.md"], err)
	}
	if f.count("tarball") != 1 || f.count("tree") != 1 {
		t.Fatalf("tarball=%d tree=%d", f.count("tarball"), f.count("tree"))
	}
	// A later run asks for the commit again, and reuses the tree it names.
	commits := f.count("commit")
	third, err := client.Tree(WithTreeCache(t.Context()), f.commit)
	if err != nil || third["README.md"] != "# knowledge\n" {
		t.Fatalf("a later run read %q %v", third["README.md"], err)
	}
	if f.count("commit") != commits+1 || f.count("tarball") != 1 {
		t.Fatalf("a later run made commit=%d tarball=%d requests", f.count("commit")-commits, f.count("tarball"))
	}
}

func TestRecentTreesAreBounded(t *testing.T) {
	var recent recentTrees
	third := strings.Repeat("x", recentTreeBytes/3)
	for _, key := range []string{"a", "b"} {
		recent.put(key, map[string]string{"f": third})
	}
	if _, ok := recent.get("a"); !ok {
		t.Fatal("a tree under the limit was not kept")
	}
	recent.put("c", map[string]string{"f": third})
	if _, ok := recent.get("b"); ok {
		t.Fatal("the least recently used tree was kept over the limit")
	}
	if _, ok := recent.get("a"); !ok || recent.bytes > recentTreeBytes {
		t.Fatalf("kept %d bytes, a=%t", recent.bytes, ok)
	}
	recent.put("huge", map[string]string{"f": third + third + third + "xxxx"})
	if _, ok := recent.get("huge"); ok || len(recent.trees) != 2 {
		t.Fatal("a tree over the limit was kept or evicted others")
	}
}

func TestTarballRedirectAllowlist(t *testing.T) {
	parse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, tc := range []struct {
		api, target string
		ok          bool
	}{
		{"https://api.github.com", "https://codeload.github.com/o/r/legacy.tar.gz/sha", true},
		{"https://api.github.com", "http://codeload.github.com/x", false},
		{"https://api.github.com", "https://evil.example/x", false},
		{"https://api.github.com", "https://user:pw@codeload.github.com/x", false},
		{"https://ghe.example/api/v3", "https://ghe.example/_codeload/x", true},
		{"https://api.ghe.example", "https://codeload.ghe.example/x", true},
		{"https://ghe.example/api/v3", "https://codeload.evil.example/x", false},
	} {
		if got := allowedTarballRedirect(parse(tc.api), parse(tc.target)); got != tc.ok {
			t.Errorf("%s -> %s = %v", tc.api, tc.target, got)
		}
	}
	// A redirect off the allowlist is refused and the tree is read blob by blob.
	f := newFakeTreeForge(corpus())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tarball/") {
			http.Redirect(w, r, "https://evil.example/archive.tgz", http.StatusFound)
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer server.Close()
	client := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", HTTP: server.Client()}
	files, err := client.Tree(t.Context(), f.commit)
	if err != nil || len(files) != len(f.files) || f.count("blob") != len(f.files) {
		t.Fatalf("redirect fallback: %v %v blobs=%d", files, err, f.count("blob"))
	}
}

func TestBranchFilesReadsBlobsWithoutTarball(t *testing.T) {
	f := newFakeTreeForge(map[string]string{"a.md": "a"})
	branch := "curator/" + strings.Repeat("0", 8) + "-0000-0000-0000-" + strings.Repeat("0", 12)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git/trees/"+branch) {
			r.URL.Path = strings.Replace(r.URL.Path, branch, f.tree, 1)
		}
		f.ServeHTTP(w, r)
	}))
	defer server.Close()
	client := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", HTTP: server.Client()}
	files, err := client.BranchFiles(t.Context(), branch)
	if err != nil || files["a.md"] != "a" || f.count("tarball") != 0 {
		t.Fatalf("branch files %v %v tarball=%d", files, err, f.count("tarball"))
	}
}
