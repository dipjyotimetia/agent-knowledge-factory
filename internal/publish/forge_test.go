package publish

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type fixtureInstallation string

func (f fixtureInstallation) Token(context.Context) (string, error) {
	return string(f), nil
}

func Test22CompleteImmutableTreeAndUnsafeSubtree(t *testing.T) {
	ctx := t.Context()
	sha := strings.Repeat("a", 40)
	root := strings.Repeat("b", 40)
	subtree := strings.Repeat("c", 40)
	body := "subtree contents"
	blob := sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(body), body))
	digest := hex.EncodeToString(blob[:])
	var unsafe atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/repos/fixture/knowledge/git/commits/" + sha:
			write(map[string]any{"tree": map[string]string{"sha": root}})
		case "/repos/fixture/knowledge/git/trees/" + root:
			if r.URL.Query().Has("recursive") {
				write(map[string]any{"truncated": true, "tree": []any{}})
			} else {
				write(map[string]any{"truncated": false, "tree": []map[string]string{{"path": "notes", "type": "tree", "mode": "040000", "sha": subtree}}})
			}
		case "/repos/fixture/knowledge/git/trees/" + subtree:
			mode, name := "100644", "note.md"
			if unsafe.Load() {
				mode, name = "120000", "../escape"
			}
			write(map[string]any{"truncated": false, "tree": []map[string]any{{"path": name, "type": "blob", "mode": mode, "sha": digest, "size": len(body)}}})
		case "/repos/fixture/knowledge/git/blobs/" + digest:
			write(map[string]string{"sha": digest, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(body))})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	forge := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge"}
	files, err := forge.Tree(ctx, sha)
	if err != nil || len(files) != 1 || files["notes/note.md"] != body {
		t.Fatalf("full tree %v %v", files, err)
	}
	unsafe.Store(true)
	// A new client, because one keeps the tree it already verified.
	forge = &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge"}
	if _, err := forge.Tree(ctx, sha); !errors.Is(err, ErrUnsafeTree) {
		t.Fatalf("unsafe subtree accepted: %v", err)
	}
}

func Test22ForgeIdentityExactPRAndAncestry(t *testing.T) {
	ctx := t.Context()
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	var installed atomic.Bool
	installed.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		repo := map[string]any{"id": 42, "full_name": "fixture/knowledge", "default_branch": "main"}
		switch r.URL.Path {
		case "/repos/fixture/knowledge":
			write(repo)
		case "/installation/repositories":
			repos := []any{}
			if installed.Load() {
				repos = append(repos, repo)
			}
			write(map[string]any{"repositories": repos})
		case "/repos/fixture/knowledge/git/ref/heads/main":
			write(map[string]any{"object": map[string]string{"sha": head}})
		case "/repos/fixture/knowledge/pulls/7":
			write(map[string]any{"number": 7, "state": "closed", "merged": true, "merge_commit_sha": head,
				"base": map[string]any{"repo": repo, "ref": "main", "sha": base},
				"head": map[string]any{"repo": repo, "ref": "curator/example", "sha": head},
			})
		case "/repos/fixture/knowledge/compare/" + base + "..." + head:
			write(map[string]any{"status": "ahead", "merge_base_commit": map[string]string{"sha": base}})
		case "/repos/fixture/knowledge/pulls":
			write([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	forge := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", Installation: "4", Tokens: fixtureInstallation("fixture")}
	identity, sha, err := forge.Resolve(ctx)
	if err != nil || identity != (Identity{"fixture/knowledge", "4", "main"}) || sha != head {
		t.Fatalf("resolve %+v %s %v", identity, sha, err)
	}
	pr, err := forge.PullRequest(ctx, 7)
	if err != nil || pr.MergeSHA != head || pr.BaseSHA != base || pr.Branch != "curator/example" {
		t.Fatalf("pull %+v %v", pr, err)
	}
	if yes, err := forge.IsAncestor(ctx, base, head); err != nil || !yes {
		t.Fatalf("ancestor %t %v", yes, err)
	}
	request := Request{ExpectedBase: base, TreeDigest: "digest", Branch: "curator/aabbccdd-aabb-aabb-aabb-aabbccddeeff",
		Files: map[string]string{"note.md": "change"}}
	if _, err := forge.CreatePullRequest(ctx, request); !errors.Is(err, ErrStaleBase) {
		t.Fatalf("stale base: %v", err)
	}
	installed.Store(false)
	if _, _, err := forge.Resolve(ctx); err == nil {
		t.Fatal("repository outside installation accepted")
	}
}

func TestPinnedPullRecoversOnlyAnIdenticalRequest(t *testing.T) {
	ctx := t.Context()
	prHead, base, tree := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	current := strings.Repeat("d", 40)
	content := "pinned content"
	branch := "curator/aabbccdd-aabb-aabb-aabb-aabbccddeeff"
	sum := sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(content), content))
	blob := hex.EncodeToString(sum[:])
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			http.NotFound(w, r)
			return
		}
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		repo := map[string]any{"id": 42, "full_name": "fixture/knowledge", "default_branch": "main"}
		switch r.URL.Path {
		case "/repos/fixture/knowledge":
			write(repo)
		case "/installation/repositories":
			write(map[string]any{"repositories": []any{repo}})
		case "/repos/fixture/knowledge/git/ref/heads/main":
			write(map[string]any{"object": map[string]string{"sha": current}})
		case "/repos/fixture/knowledge/pulls":
			write([]any{map[string]any{"number": 7, "state": "open",
				"base": map[string]any{"repo": repo, "ref": "main", "sha": current},
				"head": map[string]any{"repo": repo, "ref": branch, "sha": prHead},
			}})
		case "/repos/fixture/knowledge/git/commits/" + prHead:
			write(map[string]any{"tree": map[string]string{"sha": tree}, "parents": []map[string]string{{"sha": base}}})
		case "/repos/fixture/knowledge/git/trees/" + tree:
			write(map[string]any{"truncated": false, "tree": []map[string]any{
				{"path": "note.md", "type": "blob", "mode": "100644", "sha": blob, "size": len(content)},
			}})
		case "/repos/fixture/knowledge/git/blobs/" + blob:
			write(map[string]any{"sha": blob, "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	forge := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", Installation: "4", Tokens: fixtureInstallation("fixture")}
	files := map[string]string{"note.md": content}
	req := Request{ExpectedBase: base, TreeDigest: TreeDigest(files), Branch: branch, Files: files}
	if pr, err := forge.CreatePullRequest(ctx, req); err != nil || pr.Number != 7 {
		t.Fatalf("recover exact PR: %+v %v", pr, err)
	}
	req.TreeDigest = TreeDigest(map[string]string{"note.md": "mismatched contents"})
	if _, err := forge.CreatePullRequest(ctx, req); !errors.Is(err, ErrPRMismatch) {
		t.Fatalf("foreign contents accepted: %v", err)
	}
	if writes.Load() != 0 {
		t.Fatal("recovery made a forge write")
	}
}

func TestAllowedGitHubCalls(t *testing.T) {
	curator := "refs/heads/curator/aabbccdd-aabb-aabb-aabb-aabbccddeeff"
	repo := "/repos/acme/knowledge"
	headOID := strings.Repeat("a", 40)
	cases := []struct {
		name    string
		method  string
		path    string
		body    any
		allowed bool
	}{
		{"curator ref", http.MethodPost, repo + "/git/refs", map[string]any{"ref": curator, "sha": "abc"}, true},
		{"main ref", http.MethodPost, repo + "/git/refs", map[string]any{"ref": "refs/heads/main"}, false},
		{"put contents", http.MethodPut, repo + "/contents/x", nil, false},
		{"patch default", http.MethodPatch, repo + "/git/refs/heads/main", nil, false},
		{"put merge", http.MethodPut, repo + "/pulls/1/merge", nil, false},
		{"post merge", http.MethodPost, repo + "/pulls/1/merge", nil, false},
		{"merge pull request mutation", http.MethodPost, "/graphql", map[string]any{"query": "mutation { mergePullRequest(input:{}) { clientMutationId } }"}, false},
		{"auto merge with extra variable", http.MethodPost, "/graphql", graphBody{Query: enableAutoMergeQuery, Variables: map[string]string{"pullRequestId": "PR_kwDO1234", "expectedHeadOid": headOID, "mergeMethod": "MERGE"}}, false},
		{"enable non-skill auto merge", http.MethodPost, "/graphql", graphBody{Query: enableAutoMergeQuery, Variables: map[string]string{"pullRequestId": "PR_kwDO1234", "expectedHeadOid": headOID}}, true},
		{"enable auto merge without a pinned head", http.MethodPost, "/graphql", graphBody{Query: enableAutoMergeQuery, Variables: map[string]string{"pullRequestId": "PR_kwDO1234"}}, false},
		{"enable auto merge with a malformed head", http.MethodPost, "/graphql", graphBody{Query: enableAutoMergeQuery, Variables: map[string]string{"pullRequestId": "PR_kwDO1234", "expectedHeadOid": "main"}}, false},
		{"disable non-skill auto merge", http.MethodPost, "/graphql", graphBody{Query: disableAutoMergeQuery, Variables: map[string]string{"pullRequestId": "PR_kwDO1234"}}, true},
		{"disable auto merge with extra variable", http.MethodPost, "/graphql", graphBody{Query: disableAutoMergeQuery, Variables: map[string]string{"pullRequestId": "PR_kwDO1234", "expectedHeadOid": headOID}}, false},
		{"delete", http.MethodDelete, repo + "/git/refs/heads/curator/x", nil, false},
		{"get tree", http.MethodGet, repo + "/git/trees/abc", nil, true},
		{"post pulls", http.MethodPost, repo + "/pulls", map[string]string{"title": "t"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := allowedCall(tc.method, tc.path, tc.body)
			if tc.allowed && err != nil {
				t.Fatal(err)
			}
			if !tc.allowed && err == nil {
				t.Fatal("call was allowed")
			}
		})
	}
	if _, err := (&GitHub{Owner: "acme", Repo: "knowledge"}).CreatePullRequest(t.Context(), Request{Branch: "curator/1", Files: map[string]string{"a.md": "x"}}); err == nil || !strings.Contains(err.Error(), "pinned base required") {
		t.Fatalf("unpinned create: %v", err)
	}
}
