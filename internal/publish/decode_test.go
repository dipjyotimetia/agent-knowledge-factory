package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// rawForge serves fixed JSON bodies by path, so a test can send a shape that
// a map encoder would not produce.
func rawForge(t *testing.T, bodies map[string]string) *GitHub {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", Installation: "4", Tokens: fixtureInstallation("fixture")}
}

func pullJSON(fields string) string {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	return fmt.Sprintf(`{"number": 7, "html_url": "https://example.test/pull/7", %s
		"base": {"repo": {"full_name": "fixture/knowledge"}, "ref": "main", "sha": %q},
		"head": {"repo": {"full_name": "fixture/knowledge"}, "ref": "curator/example", "sha": %q}}`, fields, base, head)
}

// The typed pull request decode keeps the empty-value rules of the map
// reader it replaced: null and missing fields are empty, and an empty
// identity field is still a mismatch.
func TestPullRequestDecodeEdges(t *testing.T) {
	ctx := t.Context()
	head := strings.Repeat("b", 40)
	deletedFork := strings.Replace(pullJSON(`"state": "open",`),
		`"head": {"repo": {"full_name": "fixture/knowledge"}`, `"head": {"repo": null`, 1)
	cases := map[string]struct {
		body  string
		check func(PullRequest, error) bool
	}{
		"open with null merge sha": {pullJSON(`"state": "open", "merged": false, "merge_commit_sha": null,`), func(pr PullRequest, err error) bool {
			return err == nil && pr.State == "open" && pr.MergeSHA == "" && pr.HeadSHA == head && pr.Branch == "curator/example" && pr.URL != ""
		}},
		"merged with null merge sha": {pullJSON(`"state": "closed", "merged": true, "merge_commit_sha": null,`), func(_ PullRequest, err error) bool {
			return err != nil && !errors.Is(err, ErrPRMismatch)
		}},
		"deleted head fork": {deletedFork, func(_ PullRequest, err error) bool {
			return errors.Is(err, ErrPRMismatch)
		}},
		"missing base repo": {`{"number": 7, "state": "open", "base": {"ref": "main"}}`, func(_ PullRequest, err error) bool {
			return errors.Is(err, ErrPRMismatch)
		}},
		// A field of the wrong JSON type used to read as empty. It is now a
		// decode error, which no caller can take for a valid pull request.
		"wrong type": {pullJSON(`"state": "open", "merged": "true",`), func(_ PullRequest, err error) bool {
			_, typed := errors.AsType[*json.UnmarshalTypeError](err)
			return typed && !errors.Is(err, ErrPRMismatch)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			forge := rawForge(t, map[string]string{"/repos/fixture/knowledge/pulls/7": tc.body})
			pr, err := forge.PullRequest(ctx, 7)
			if !tc.check(pr, err) {
				t.Fatalf("pr=%+v err=%v", pr, err)
			}
		})
	}
}

// An empty file is a blob whose content is "". Only a missing or null
// content is unsafe.
func TestBlobContentPresence(t *testing.T) {
	ctx := t.Context()
	sha := strings.Repeat("c", 40)
	path := "/repos/fixture/knowledge/git/blobs/" + sha
	for body, want := range map[string]error{
		fmt.Sprintf(`{"sha": %q, "encoding": "base64", "content": ""}`, sha):   nil,
		fmt.Sprintf(`{"sha": %q, "encoding": "base64"}`, sha):                  ErrUnsafeTree,
		fmt.Sprintf(`{"sha": %q, "encoding": "base64", "content": null}`, sha): ErrUnsafeTree,
		fmt.Sprintf(`{"sha": %q, "encoding": "utf-8", "content": ""}`, sha):    ErrUnsafeTree,
		`{"sha": "other", "encoding": "base64", "content": ""}`:                ErrUnsafeTree,
	} {
		forge := rawForge(t, map[string]string{path: body})
		got, err := forge.blob(ctx, sha)
		if !errors.Is(err, want) || (want == nil && got != "") {
			t.Fatalf("%s: got %q err=%v", body, got, err)
		}
	}
}

// A repository ID must be present, and the installation list must hold the
// same ID exactly. IDs above 2^53 that a float64 would round together do
// not match.
func TestInstallationRepositoryIDIsExact(t *testing.T) {
	ctx := t.Context()
	head := strings.Repeat("b", 40)
	for name, tc := range map[string]struct {
		repo, listed string
		ok           bool
	}{
		"same id":         {`9007199254740993`, `9007199254740993`, true},
		"rounds together": {`9007199254740993`, `9007199254740992`, false},
		"missing id":      {`null`, `null`, false},
	} {
		t.Run(name, func(t *testing.T) {
			forge := rawForge(t, map[string]string{
				"/repos/fixture/knowledge":                    fmt.Sprintf(`{"id": %s, "full_name": "fixture/knowledge", "default_branch": "main"}`, tc.repo),
				"/installation/repositories":                  fmt.Sprintf(`{"repositories": [{"id": %s, "full_name": "fixture/knowledge"}]}`, tc.listed),
				"/repos/fixture/knowledge/git/ref/heads/main": fmt.Sprintf(`{"object": {"sha": %q}}`, head),
			})
			_, sha, err := forge.Resolve(ctx)
			if (err == nil) != tc.ok || (tc.ok && sha != head) {
				t.Fatalf("sha=%s err=%v", sha, err)
			}
		})
	}
	forge := rawForge(t, map[string]string{
		"/repos/fixture/knowledge":   `{"id": 1, "full_name": "fixture/knowledge", "default_branch": "main"}`,
		"/installation/repositories": `{"repositories": null}`,
	})
	if _, _, err := forge.Resolve(ctx); err == nil || !strings.Contains(err.Error(), "invalid installation repository list") {
		t.Fatalf("null repository list: %v", err)
	}
}
