package publish

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// curatorRefPattern is the only ref the App may create.
var curatorRefPattern = regexp.MustCompile(`^refs/heads/curator/[0-9a-f-]{36}$`)

// GitHub opens a pull request with a GitHub App or installation token.
// It refuses any URL that would merge.
// Branch is the protected default branch. An empty value means main.
type GitHub struct {
	BaseURL      string
	Owner        string
	Repo         string
	Branch       string
	Installation string
	Token        string
	Tokens       TokenSource
	HTTP         *http.Client
	// Limits bounds tree reads and GET retries. Zero fields take the
	// defaults in config.Forge.
	Limits config.Forge

	// sleep and now are replaced in tests.
	sleep func(context.Context, time.Duration) error
	now   func() time.Time
}

// TokenSource supplies a GitHub token. Installation tokens expire, so the
// source may mint a new one.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// CreatePullRequest pushes a pinned curator branch and opens a pull request.
// It does not merge. A request without ExpectedBase is refused.
func (g *GitHub) CreatePullRequest(ctx context.Context, req Request) (Result, error) {
	if req.ExpectedBase == "" {
		return Result{}, errors.New("pinned base required")
	}
	return g.createPinnedPull(ctx, req)
}

// BranchFiles reads the tree at a curator branch. The ref must be a curator branch name.
func (g *GitHub) BranchFiles(ctx context.Context, branch string) (map[string]string, error) {
	if !strings.HasPrefix(branch, "curator/") || strings.Contains(branch, "..") {
		return nil, fmt.Errorf("refusing to read ref %q", branch)
	}
	// A branch name is not an exact commit, so its bytes come blob by blob.
	return g.completeTree(ctx, branch, "")
}

// Tree reads the file contents committed at sha. Callers use it after DefaultHead
// matches that sha, so the indexed bytes are the merged tree. Within a context
// from WithTreeCache, a Git tree already read is not downloaded again.
func (g *GitHub) Tree(ctx context.Context, sha string) (map[string]string, error) {
	if !validSHA(sha) {
		return nil, errors.New("refusing to read a tree that is not a commit SHA")
	}
	commit, err := g.getJSON(ctx, http.MethodGet, g.repoPath("/git/commits/"+sha), nil)
	if err != nil {
		return nil, err
	}
	tree, _ := nestedString(commit, "tree", "sha")
	if !validSHA(tree) {
		return nil, ErrUnsafeTree
	}
	cache := treeCacheFrom(ctx)
	if files, ok := cache.get(g.cacheKey(tree)); ok {
		return files, nil
	}
	files, err := g.completeTree(ctx, tree, sha)
	if err != nil {
		return nil, err
	}
	cache.put(g.cacheKey(tree), files)
	return maps.Clone(files), nil
}

func (g *GitHub) blob(ctx context.Context, sha string) (string, error) {
	payload, err := g.getJSON(ctx, http.MethodGet, g.repoPath("/git/blobs/"+sha), nil)
	if err != nil {
		return "", err
	}
	encoded, ok := payload["content"].(string)
	if !ok || payload["encoding"] != "base64" || payload["sha"] != sha {
		return "", ErrUnsafeTree
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(encoded, "\n", ""))
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func (g *GitHub) repoPath(suffix string) string {
	return fmt.Sprintf("/repos/%s/%s%s", g.Owner, g.Repo, suffix)
}

func pullResult(opened map[string]any, branch string) Result {
	number, _ := opened["number"].(float64)
	url, _ := opened["html_url"].(string)
	head, _ := nestedString(opened, "head", "sha")
	return Result{Number: int(number), URL: url, HeadSHA: head, Branch: branch}
}

func nestedString(object map[string]any, keys ...string) (string, bool) {
	var current any = object
	for _, key := range keys {
		next, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current = next[key]
	}
	value, ok := current.(string)
	return value, ok && value != ""
}

func (g *GitHub) branch() (string, error) {
	branch := g.Branch
	if branch == "" {
		branch = "main"
	}
	if strings.Contains(branch, "..") || strings.ContainsAny(branch, " \t\\") || strings.HasPrefix(branch, "/") {
		return "", fmt.Errorf("invalid default branch %q", branch)
	}
	return branch, nil
}

// DefaultHead reads the configured default branch. It does not change it.
func (g *GitHub) DefaultHead(ctx context.Context) (string, error) {
	branch, err := g.branch()
	if err != nil {
		return "", err
	}
	payload, err := g.getJSON(ctx, "GET", g.repoPath("/git/ref/heads/"+escapeRepoPath(branch)), nil)
	if err != nil {
		return "", err
	}
	sha, _ := nestedString(payload, "object", "sha")
	if sha == "" {
		return "", errors.New("default branch has no sha")
	}
	return sha, nil
}

func (g *GitHub) getJSON(ctx context.Context, method, path string, body any) (map[string]any, error) {
	raw, status, header, err := g.requestFull(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, g.statusError(method, status, header, raw)
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

// allowedCall is the GitHub write allowlist. GET may read the knowledge
// repository and the installation repository list used to prove identity.
// POST may create a tree, a commit, a pull request, or a curator ref, or
// send the one non-skill auto-merge GraphQL mutation from automerge.go.
// PUT, PATCH and DELETE are refused. Any REST path that merges is refused.
func allowedCall(method, path string, body any) error {
	if strings.Contains(path, "/merge") {
		return errors.New("refusing to merge")
	}
	clean, _, _ := strings.Cut(path, "?")
	switch method {
	case http.MethodGet:
		if repoScoped(clean) || clean == "/installation/repositories" {
			return nil
		}
		return fmt.Errorf("refusing github read %s", clean)
	case http.MethodPost:
		if clean == "/graphql" {
			return allowAutoMergeGraphQL(body)
		}
		if !repoScoped(clean) {
			return fmt.Errorf("refusing github POST %s", clean)
		}
		switch {
		case strings.HasSuffix(clean, "/git/trees"), strings.HasSuffix(clean, "/git/commits"), strings.HasSuffix(clean, "/pulls"):
			return nil
		case pullReviewersPath.MatchString(clean):
			// Review escalation (reviewers.go): ask for reviewers, never approve.
			return nil
		case strings.HasSuffix(clean, "/git/refs"):
			ref, ok := requestRef(body)
			if ok && curatorRefPattern.MatchString(ref) {
				return nil
			}
			return errors.New("refusing to create a ref outside curator/")
		default:
			return fmt.Errorf("refusing github POST %s", clean)
		}
	default:
		return fmt.Errorf("refusing github %s %s", method, clean)
	}
}

func repoScoped(path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	return len(parts) >= 3 && parts[0] == "repos" && parts[1] != "" && parts[2] != ""
}

func requestRef(body any) (string, bool) {
	switch body := body.(type) {
	case map[string]any:
		ref, ok := body["ref"].(string)
		return ref, ok
	case map[string]string:
		ref, ok := body["ref"]
		return ref, ok
	default:
		return "", false
	}
}

func (g *GitHub) requestRaw(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	raw, status, _, err := g.requestFull(ctx, method, path, body)
	return raw, status, err
}

// requestFull is requestRaw with the response headers, which a caller needs
// to tell a rate limit from a permission refusal.
func (g *GitHub) requestFull(ctx context.Context, method, path string, body any) ([]byte, int, http.Header, error) {
	resp, err := g.send(ctx, method, path, body, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil {
		telemetry.GitHubRequests.Inc(method, "error")
		return nil, resp.StatusCode, resp.Header, err
	}
	if len(raw) > 16<<20 {
		telemetry.GitHubRequests.Inc(method, "error")
		return nil, resp.StatusCode, resp.Header, errors.New("github response exceeds limit")
	}
	result := "ok"
	if resp.StatusCode >= 400 {
		result = "error"
	}
	telemetry.GitHubRequests.Inc(method, result)
	return raw, resp.StatusCode, resp.Header, nil
}

// statusError builds the error for a failed call. A 429, or a 403 that is a
// primary or secondary rate limit (X-RateLimit-Remaining: 0 with a reset, a
// Retry-After header, or GitHub's rate limit message), is marked RateLimited
// with the wait GitHub asks for. Any other 403 is a refusal and is unmarked.
func (g *GitHub) statusError(method string, status int, header http.Header, body []byte) *HTTPError {
	out := &HTTPError{Method: method, Status: status}
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return out
	}
	if header == nil {
		header = http.Header{}
	}
	if d, ok := g.retryAfter(header); ok {
		out.RateLimited, out.RetryAfter = true, d
	} else if d, ok := g.rateLimitReset(header); ok {
		out.RateLimited, out.RetryAfter = true, d
	} else if status == http.StatusTooManyRequests {
		out.RateLimited = true
	} else if bytes.Contains(bytes.ToLower(body[:min(len(body), peekLimit)]), []byte("secondary rate limit")) {
		out.RateLimited, out.RetryAfter = true, secondaryLimitWait
	}
	return out
}

// GitHubTimeout is the HTTP client timeout for GitHub calls. AKF_GITHUB_TIMEOUT
// overrides the 30s default. An invalid value keeps the default.
func GitHubTimeout() time.Duration {
	raw := os.Getenv("AKF_GITHUB_TIMEOUT")
	if raw == "" {
		return 30 * time.Second
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return 30 * time.Second
	}
	return parsed
}

func urlQuery(value string) string {
	return url.QueryEscape(value)
}

// HTTPError contains the status and request method without the response body.
// RateLimited marks a 429 or a rate-limit 403, and RetryAfter is the wait
// GitHub asked for (zero when it named none). The durable operation retries
// a rate limit later. A 403 that is not one is a refusal.
type HTTPError struct {
	Method      string
	Status      int
	RateLimited bool
	RetryAfter  time.Duration
}

func (e *HTTPError) Error() string {
	if e.RateLimited {
		return fmt.Sprintf("github %s: %d (rate limited)", e.Method, e.Status)
	}
	return fmt.Sprintf("github %s: %d", e.Method, e.Status)
}
