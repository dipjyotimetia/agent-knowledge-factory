package github_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
)

const (
	oldHead = "1111111111111111111111111111111111111111"
	newHead = "2222222222222222222222222222222222222222"
)

type fakeRepo struct {
	treeEntries  int
	truncated    bool
	compareFiles int
	comparePatch int
	contents     map[string]func(w http.ResponseWriter)
	pages        []string
}

func (f *fakeRepo) serve(t *testing.T) *github.Connector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/repos/o/r"
		p := r.URL.Path
		switch {
		case p == base:
			_ = json.NewEncoder(w).Encode(map[string]any{"visibility": "private", "private": true})
		case strings.HasPrefix(p, base+"/commits/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": newHead})
		case strings.HasPrefix(p, base+"/git/trees/"):
			var tree []map[string]any
			for i := range f.treeEntries {
				dir := "src"
				if i%4 == 0 {
					dir = "docs"
				}
				tree = append(tree, map[string]any{"path": fmt.Sprintf("%s/%06d-a-reasonably-long-file-name.md", dir, i), "type": "blob", "sha": strings.Repeat("a", 40), "size": 100, "mode": "100644", "url": "https://api.github.com/repos/o/r/git/blobs/" + strings.Repeat("a", 40)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": newHead, "truncated": f.truncated, "tree": tree})
		case strings.HasPrefix(p, base+"/compare/"):
			f.pages = append(f.pages, r.URL.Query().Get("page"))
			var files []map[string]any
			if r.URL.Query().Get("page") == "1" {
				for i := range f.compareFiles {
					status := "modified"
					if i%2 == 1 {
						status = "removed"
					}
					files = append(files, map[string]any{"filename": fmt.Sprintf("docs/f%04d.md", i), "status": status, "sha": strings.Repeat("b", 40), "patch": strings.Repeat("+", f.comparePatch)})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ahead", "files": files})
		case strings.HasPrefix(p, base+"/contents/"):
			if h, ok := f.contents[strings.TrimPrefix(p, base+"/contents/")]; ok {
				h(w)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return github.NewConnector(github.ConnectorConfig{
		SourceID: "gh", Owner: "o", Repo: "r", TrackedRef: "main", BaseURL: srv.URL,
		Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}, PathPrefixes: []string{"docs/"},
		MaxBytes: 1 << 20, MaxEntries: 5000, AllowLoopback: true, HTTP: srv.Client(),
	})
}

// A recursive tree larger than the per-document cap still lists: listings
// have their own bound.
func TestTreeListingIsNotBoundByDocumentCap(t *testing.T) {
	f := &fakeRepo{treeEntries: 8000} // about 2 MiB of JSON, 2000 allowlisted files
	page, err := f.serve(t).Discover(context.Background(), ingestion.Scope{}, "", 500)
	if err != nil {
		t.Fatalf("tree: %v", err)
	}
	if len(page.Changes) != 500 || !page.More || !page.ListsAll {
		t.Fatalf("page: %d more=%v all=%v", len(page.Changes), page.More, page.ListsAll)
	}
}

// A tree GitHub truncated is never a complete listing.
func TestTruncatedTreeIsNotAFullListing(t *testing.T) {
	f := &fakeRepo{treeEntries: 3, truncated: true}
	page, err := f.serve(t).Discover(context.Background(), ingestion.Scope{}, "", 500)
	if err != nil || page.ListsAll || page.Flag != "tree-truncated" {
		t.Fatalf("truncated tree: %+v %v", page, err)
	}
}

// The compare file list comes once, on the first page, and holds at most 300
// files. A diff at that ceiling may have lost files (and so deletions), so it
// rescans the tree instead of trusting the diff.
func TestCompareAtFileCeilingRescans(t *testing.T) {
	f := &fakeRepo{compareFiles: 300}
	page, err := f.serve(t).Discover(context.Background(), ingestion.Scope{}, ingestion.Cursor("at:"+oldHead), 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 0 || page.Flag != "diff-truncated" || string(page.Next) != "tree:"+newHead+":0" || !page.More {
		t.Fatalf("300-file diff trusted: %d changes, flag %q, next %q", len(page.Changes), page.Flag, page.Next)
	}
}

// A compare under the file ceiling can still pass the listing cap (long
// patches). It rescans the tree rather than failing every run while the
// range never shrinks.
func TestCompareOverListingCapRescans(t *testing.T) {
	f := &fakeRepo{compareFiles: 10, comparePatch: 1 << 20}
	page, err := f.serve(t).Discover(context.Background(), ingestion.Scope{}, ingestion.Cursor("at:"+oldHead), 500)
	if err != nil {
		t.Fatalf("oversized compare: %v", err)
	}
	if len(page.Changes) != 0 || page.Flag != "diff-truncated" || string(page.Next) != "tree:"+newHead+":0" || !page.More {
		t.Fatalf("oversized compare: %d changes, flag %q, next %q", len(page.Changes), page.Flag, page.Next)
	}
}

// Under the ceiling every file of the first page is used, paged locally by
// limit, and page 2 (which carries no files) is never needed.
func TestComparePagesFilesLocally(t *testing.T) {
	f := &fakeRepo{compareFiles: 250}
	conn := f.serve(t)
	cursor := ingestion.Cursor("at:" + oldHead)
	seen := map[string]bool{}
	deletes := 0
	for range 10 {
		page, err := conn.Discover(context.Background(), ingestion.Scope{}, cursor, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range page.Changes {
			seen[ch.Location] = true
			if ch.Kind == ingestion.ChangeDelete {
				deletes++
			}
		}
		cursor = page.Next
		if !page.More {
			break
		}
	}
	if len(seen) != 250 || deletes != 125 || string(cursor) != "at:"+newHead {
		t.Fatalf("seen %d deletes %d cursor %q", len(seen), deletes, cursor)
	}
	for _, p := range f.pages {
		if p != "1" {
			t.Fatalf("compare page %s requested", p)
		}
	}
	// An older page cursor restarts at the first file rather than reading an
	// empty page 2 and declaring the diff done.
	page, err := conn.Discover(context.Background(), ingestion.Scope{}, ingestion.Cursor("cmp:"+oldHead+":"+newHead+":2"), 500)
	if err != nil || len(page.Changes) != 250 {
		t.Fatalf("legacy cursor: %d %v", len(page.Changes), err)
	}
}

// A path that is not a readable file at that commit is a per-object reject.
// A plain 403 is a refusal, never a vanished object.
func TestFetchClassifiesDeterministicAndForbidden(t *testing.T) {
	obj := func(v map[string]any) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(v) }
	}
	f := &fakeRepo{contents: map[string]func(http.ResponseWriter){
		"docs/link.md":  obj(map[string]any{"type": "symlink", "target": "../x"}),
		"docs/sub":      obj(map[string]any{"type": "submodule"}),
		"docs/large.md": obj(map[string]any{"type": "file", "encoding": "none", "content": "", "size": 500}),
		"docs/dir":      func(w http.ResponseWriter) { _, _ = w.Write([]byte(`[{"type":"file","name":"a.md"}]`)) },
		"docs/bad.md":   obj(map[string]any{"type": "file", "encoding": "base64", "content": "!!!", "size": 3}),
		"docs/denied.md": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		},
		"docs/near.md": obj(map[string]any{"type": "file", "encoding": "base64", "size": 900 << 10,
			"content": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("ok ", 300<<10)))}),
	}}
	conn := f.serve(t)
	fetch := func(path string) error {
		_, err := conn.Fetch(context.Background(), ingestion.ImmutableSourceRef{SourceID: "gh", Location: "github://o/r/" + path, Version: newHead})
		return err
	}
	for _, p := range []string{"docs/link.md", "docs/sub", "docs/large.md", "docs/dir", "docs/bad.md"} {
		if err := fetch(p); !errors.Is(err, ingestion.ErrContentRejected) {
			t.Errorf("%s: %v", p, err)
		}
	}
	if err := fetch("docs/denied.md"); !errors.Is(err, ingestion.ErrUnauthorized) || errors.Is(err, ingestion.ErrNotFound) {
		t.Errorf("403: %v", err)
	}
	// A document under max_bytes whose base64 response is over it is read.
	if err := fetch("docs/near.md"); err != nil {
		t.Errorf("900 KiB document: %v", err)
	}
	if err := fetch("docs/missing.md"); !errors.Is(err, github.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
}
