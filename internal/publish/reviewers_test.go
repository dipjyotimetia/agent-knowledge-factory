package publish

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubRequestReviewersOnlyOnOpenCuratorPR(t *testing.T) {
	sha := strings.Repeat("a", 40)
	state, branch := "open", "curator/0b0c7a8e-8f2c-4e5a-9d10-1a2b3c4d5e6f"
	var posted map[string][]string
	var writes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/7"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 7, "state": state,
				"head": map[string]any{"sha": sha, "ref": branch, "repo": map[string]any{"full_name": "acme/knowledge"}},
				"base": map[string]any{"sha": sha, "ref": "main", "repo": map[string]any{"full_name": "acme/knowledge"}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls/7/requested_reviewers"):
			writes++
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &posted)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":7}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	gh := &GitHub{BaseURL: srv.URL, Owner: "acme", Repo: "knowledge", Token: "token", HTTP: srv.Client()}
	ctx := context.Background()

	if err := gh.RequestReviewers(ctx, ReviewerRequest{Number: 7}); err != nil || writes != 0 {
		t.Fatalf("empty request wrote: %v %d", err, writes)
	}
	req := ReviewerRequest{Number: 7, Reviewers: []string{"alice"}, TeamReviewers: []string{"owners"}}
	if err := gh.RequestReviewers(ctx, req); err != nil {
		t.Fatal(err)
	}
	if writes != 1 || len(posted["reviewers"]) != 1 || posted["reviewers"][0] != "alice" || posted["team_reviewers"][0] != "owners" {
		t.Fatalf("posted %v (%d writes)", posted, writes)
	}
	state = "closed"
	if err := gh.RequestReviewers(ctx, req); !errors.Is(err, ErrNotReviewable) || writes != 1 {
		t.Fatalf("closed PR: %v %d", err, writes)
	}
	state, branch = "open", "feature/x"
	if err := gh.RequestReviewers(ctx, req); !errors.Is(err, ErrNotReviewable) || writes != 1 {
		t.Fatalf("non-curator PR: %v %d", err, writes)
	}
}

func TestMemoryRequestReviewers(t *testing.T) {
	m := NewMemory(strings.Repeat("b", 40), map[string]string{"a.md": "x"})
	ctx := context.Background()
	if err := m.RequestReviewers(ctx, ReviewerRequest{Number: 1, Reviewers: []string{"alice"}}); !errors.Is(err, ErrNotReviewable) {
		t.Fatalf("missing PR: %v", err)
	}
	res, err := m.CreatePullRequest(ctx, Request{Branch: "curator/x", ExpectedBase: strings.Repeat("b", 40), Files: map[string]string{"a.md": "y"}, Title: "t", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RequestReviewers(ctx, ReviewerRequest{Number: res.Number, Reviewers: []string{"alice"}}); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.RequestedReviewers(res.Number); !ok || got.Reviewers[0] != "alice" {
		t.Fatalf("recorded %+v %v", got, ok)
	}
}
