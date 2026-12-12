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
	commit, err := getJSON[ghCommit](ctx, g, g.repoPath("/git/commits/"+sha))
	if err != nil {
		return nil, err
	}
	tree := commit.Tree.SHA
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
	payload, err := getJSON[ghBlob](ctx, g, g.repoPath("/git/blobs/"+sha))
	if err != nil {
		return "", err
	}
	// An empty file has content "", so only a missing or null content is unsafe.
	if payload.Content == nil || payload.Encoding != "base64" || payload.SHA != sha {
		return "", ErrUnsafeTree
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(*payload.Content, "\n", ""))
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func (g *GitHub) repoPath(suffix string) string {
	return fmt.Sprintf("/repos/%s/%s%s", g.Owner, g.Repo, suffix)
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
	payload, err := getJSON[ghRef](ctx, g, g.repoPath("/git/ref/heads/"+escapeRepoPath(branch)))
	if err != nil {
		return "", err
	}
	sha := payload.Object.SHA
	if sha == "" {
		return "", errors.New("default branch has no sha")
	}
	return sha, nil
}

// callJSON sends one GitHub call and decodes a 2xx response into T. A
// non-2xx status is a *HTTPError built from the status and headers, never the
// body. An empty body decodes to the zero T. JSON null or a missing field
// leaves the zero value, as reading an absent map key did; a field of the
// wrong JSON type is a decode error rather than an empty value.
func callJSON[T any](ctx context.Context, g *GitHub, method, path string, body any) (T, error) {
	var out T
	raw, status, header, err := g.requestFull(ctx, method, path, body)
	if err != nil {
		return out, err
	}
	if status >= 300 {
		return out, g.statusError(method, status, header, raw)
	}
	if len(raw) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

// getJSON reads path and decodes the response into T.
func getJSON[T any](ctx context.Context, g *GitHub, path string) (T, error) {
	return callJSON[T](ctx, g, http.MethodGet, path, nil)
}

// postJSON sends body to path and decodes the response into T. A caller
// that reads nothing back uses struct{}, which still requires a JSON object.
func postJSON[T any](ctx context.Context, g *GitHub, path string, body any) (T, error) {
	return callJSON[T](ctx, g, http.MethodPost, path, body)
}

// The GitHub REST response shapes the forge reads. Each holds only the
// fields a caller checks; GitHub sends many more, which are ignored.

// ghObject is any object GitHub identifies by SHA: a commit, a tree, a
// commit parent or a ref target.
type ghObject struct {
	SHA string `json:"sha"`
}

// ghRef is GET /git/ref/heads/{branch}.
type ghRef struct {
	Object ghObject `json:"object"`
}

// ghCommit is a Git commit from /git/commits.
type ghCommit struct {
	SHA     string     `json:"sha"`
	Tree    ghObject   `json:"tree"`
	Parents []ghObject `json:"parents"`
}

// ghBlob is GET /git/blobs/{sha}. Content is a pointer because an empty file
// has content "", which is not the same as no content.
type ghBlob struct {
	Content  *string `json:"content"`
	Encoding string  `json:"encoding"`
	SHA      string  `json:"sha"`
}

// ghRepo is a repository, from GET /repos/{owner}/{repo} or the installation
// repository list. ID is a pointer so a missing or null ID is refused.
type ghRepo struct {
	ID            *int64 `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

// ghInstallationRepos is one page of GET /installation/repositories.
type ghInstallationRepos struct {
	Repositories []ghRepo `json:"repositories"`
}

// ghPullSide is the base or head of a pull request. Repo is null when a
// head fork was deleted, which leaves FullName empty.
type ghPullSide struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

// ghPull is a pull request from GET or POST /pulls.
type ghPull struct {
	Number         int        `json:"number"`
	HTMLURL        string     `json:"html_url"`
	State          string     `json:"state"`
	Merged         bool       `json:"merged"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Base           ghPullSide `json:"base"`
	Head           ghPullSide `json:"head"`
}

// ghCompare is GET /compare/{base}...{head}.
type ghCompare struct {
	Status          string   `json:"status"`
	MergeBaseCommit ghObject `json:"merge_base_commit"`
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
