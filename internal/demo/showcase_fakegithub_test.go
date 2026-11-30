package demo_test

import (
	"crypto/sha1" // #nosec G505 -- fixture content ids, not security
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// demoGitHub is a deterministic GitHub REST fake: ref resolution, trees, compare,
// contents and repository visibility. It is recorded-response territory: a
// scenario serves only what the fixture committed, and nothing leaves the process.
func demoSHA(n int) string { return fmt.Sprintf("%040x", n) }

// demoGitHub is a deterministic GitHub REST fake. It is the only network the
// default tests use, and it serves tracked-ref scans: ref resolution, trees,
// compare, contents and repository visibility.
type demoGitHub struct {
	mu       sync.Mutex
	srv      *httptest.Server
	owner    string
	repo     string
	refs     map[string]string
	trees    map[string]map[string]string
	diverged map[string]bool
	// repoStatus is the status of GET /repos/{o}/{r}.
	repoStatus int
	// fetches counts contents requests by "path@sha".
	fetches  map[string]int
	requests int
	// methods counts requests by HTTP method: a showcase source is read-only.
	methods map[string]int
	// limitCommits answers 429 to this many commit-resolution requests.
	limitCommits int
	retryAfter   string
	// failContents makes every contents request fail with this status.
	failContents int
	oversize     map[string]bool
	tokens       []string
}

func newDemoGitHub(t testing.TB) *demoGitHub {
	t.Helper()
	f := &demoGitHub{owner: "acme", repo: "docs", refs: map[string]string{}, trees: map[string]map[string]string{}, diverged: map[string]bool{},
		repoStatus: http.StatusOK, fetches: map[string]int{}, oversize: map[string]bool{}, methods: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *demoGitHub) host() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func demoBlobSHA(content string) string {
	sum := sha1.Sum([]byte("blob " + content)) // #nosec G401 -- fixture content id
	return hex.EncodeToString(sum[:])
}

func (f *demoGitHub) commit(id string, files map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees[id] = files
}

func (f *demoGitHub) point(ref, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs[ref] = id
}

func (f *demoGitHub) fetchCount(path, id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches[path+"@"+id]
}

func (f *demoGitHub) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *demoGitHub) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	f.methods[r.Method]++
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	base := "/repos/" + f.owner + "/" + f.repo
	path := r.URL.Path
	switch {
	case path == base:
		if f.repoStatus != http.StatusOK {
			w.WriteHeader(f.repoStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"private": true, "visibility": "private"})
	case strings.HasPrefix(path, base+"/commits/"):
		if f.limitCommits > 0 {
			f.limitCommits--
			w.Header().Set("Retry-After", demoFirst(f.retryAfter, "1"))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		ref := strings.TrimPrefix(path, base+"/commits/")
		id, ok := f.refs[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": id})
	case strings.HasPrefix(path, base+"/git/trees/"):
		files, ok := f.trees[strings.TrimPrefix(path, base+"/git/trees/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var entries []map[string]any
		for p, c := range files {
			entries = append(entries, map[string]any{"path": p, "type": "blob", "sha": demoBlobSHA(c), "size": len(c)})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i]["path"].(string) < entries[j]["path"].(string) })
		_ = json.NewEncoder(w).Encode(map[string]any{"truncated": false, "tree": entries})
	case strings.HasPrefix(path, base+"/compare/"):
		f.compare(w, r, strings.TrimPrefix(path, base+"/compare/"))
	case strings.HasPrefix(path, base+"/contents/"):
		p := strings.TrimPrefix(path, base+"/contents/")
		id := r.URL.Query().Get("ref")
		f.fetches[p+"@"+id]++
		if f.failContents != 0 {
			w.WriteHeader(f.failContents)
			return
		}
		content, ok := f.trees[id][p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if f.oversize[p] {
			content = strings.Repeat("x", 3<<20)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "size": len(content), "content": base64.StdEncoding.EncodeToString([]byte(content))})
	default:
		http.NotFound(w, r)
	}
}

func (f *demoGitHub) compare(w http.ResponseWriter, r *http.Request, spec string) {
	a, b, _ := strings.Cut(spec, "...")
	from, okA := f.trees[a]
	to, okB := f.trees[b]
	if !okA || !okB {
		http.NotFound(w, r)
		return
	}
	status := "ahead"
	if f.diverged[b] {
		status = "diverged"
	}
	var files []map[string]any
	var paths []string
	for p := range from {
		paths = append(paths, p)
	}
	for p := range to {
		if _, ok := from[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	removed := map[string]string{}
	for _, p := range paths {
		if _, still := to[p]; !still {
			removed[from[p]] = p
		}
	}
	for _, p := range paths {
		old, inFrom := from[p]
		now, inTo := to[p]
		switch {
		case inFrom && !inTo:
			if _, renamed := f.renamedTo(to, from, p); renamed {
				continue
			}
			files = append(files, map[string]any{"filename": p, "status": "removed", "sha": demoBlobSHA(old)})
		case !inFrom && inTo:
			if prev, ok := removed[now]; ok {
				files = append(files, map[string]any{"filename": p, "previous_filename": prev, "status": "renamed", "sha": demoBlobSHA(now)})
				continue
			}
			files = append(files, map[string]any{"filename": p, "status": "added", "sha": demoBlobSHA(now)})
		case old != now:
			files = append(files, map[string]any{"filename": p, "status": "modified", "sha": demoBlobSHA(now)})
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "files": files})
}

// renamedTo reports whether the removed path's content now lives at a new path.
func (f *demoGitHub) renamedTo(to, from map[string]string, p string) (string, bool) {
	for q, c := range to {
		if _, existed := from[q]; !existed && c == from[p] {
			return q, true
		}
	}
	return "", false
}

func demoFirst(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (f *demoGitHub) methodCounts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for k, v := range f.methods {
		out[k] = v
	}
	return out
}

func (f *demoGitHub) seenTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}
