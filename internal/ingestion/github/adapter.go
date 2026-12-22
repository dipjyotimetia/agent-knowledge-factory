// Package github fetches pinned files from GitHub. It is read-only: there is
// no method that creates, updates, or merges anything.
package github

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

const (
	defaultBaseURL = "https://api.github.com"
	maxBytes       = 2 << 20
	maxRedirects   = 2
	// maxBackoff caps one wait between retries.
	maxBackoff = 2 * time.Second
)

// ErrNotAllowlisted means the host, path, or ref is outside the configured scope.
var ErrNotAllowlisted = ingestion.ErrNotAllowlisted

// ErrRateLimited means GitHub asked the client to stop or the recorded budget is spent.
var ErrRateLimited = ingestion.ErrRateLimited

// ErrNotFound means the pinned path does not exist.
var ErrNotFound = ingestion.ErrNotFound

// Allowlist is the only set of hosts and paths the adapter will fetch. Commit
// SHAs come from PinSHA and the revisions the adapter was asked to track.
type Allowlist struct {
	Hosts         []string
	Owner         string
	Repo          string
	PathPrefixes  []string
	ClassByPrefix map[string]string
}

// ACL is the repository visibility observed with the snapshot.
type ACL struct {
	Visibility string
	Private    bool
}

// Snapshot is one pinned file. Digest is sha256 of the raw bytes, not the Git blob id.
type Snapshot struct {
	Location       string
	Revision       string
	Digest         string
	Content        []byte
	ETag           string
	NotModified    bool
	ACL            ACL
	Classification string
}

// Adapter reads the GitHub contents API.
//
// The exported fields are configuration. Set them before the first Fetch
// (New and NewConnector do) and do not change them afterwards: they are read
// without a lock. mu guards only the state the adapter itself builds up
// (exhausted, repoACL, extraRevs, fallback). Token is a resolved credential;
// String and GoString omit it.
type Adapter struct {
	BaseURL    string
	HTTP       *http.Client
	Token      string `json:"-"`
	Allow      Allowlist
	PinSHA     string
	MaxRetries int
	// Reserve, when set, is called before every HTTP request attempt,
	// including retries and the repository visibility check. An error from it
	// prevents the request (source connectors).
	Reserve func(context.Context) error
	// MaxBytes caps one response body. Zero means the default.
	MaxBytes int
	// Sleep waits between retries. It returns an error when the wait was cut
	// short, which stops the request. Nil means a real, capped wait.
	Sleep func(context.Context, time.Duration) error

	mu        sync.Mutex
	exhausted bool
	repoACL   *ACL
	extraRevs []string
	// fallback is the safehttp client built on first use when HTTP is nil.
	fallback *http.Client
}

// String implements fmt.Stringer without the token.
func (a *Adapter) String() string {
	return ingestion.Redacted("github.Adapter", a.Allow.Owner+"/"+a.Allow.Repo, a.Token)
}

// GoString implements fmt.GoStringer without the token.
func (a *Adapter) GoString() string { return a.String() }

// New returns an adapter that talks only to allowlisted https hosts
// (http is accepted for 127.0.0.1 test servers).
func New(allow Allowlist, pinSHA string) *Adapter {
	a := newAdapter(allow, pinSHA)
	a.HTTP = safeClient(allow.Hosts, false, redirectBudget{a})
	return a
}

// newAdapter returns an adapter with no HTTP client. client builds the
// safehttp client on first use unless the caller sets HTTP.
func newAdapter(allow Allowlist, pinSHA string) *Adapter {
	return &Adapter{
		BaseURL:    defaultBaseURL,
		Allow:      allow,
		PinSHA:     pinSHA,
		MaxRetries: 2,
	}
}

// safeClient is the only client the adapter builds: safehttp address
// vetting, same-origin redirects with a budget per hop, and a timeout.
func safeClient(hosts []string, allowLoopback bool, budget safehttp.Budget) *http.Client {
	return safehttp.New(safehttp.Policy{Hosts: hosts, AllowLoopback: allowLoopback, MaxRedirects: maxRedirects, Timeout: 15 * time.Second,
		Budget: budget}).HTTPClient()
}

// redirectBudget charges each redirect hop to the adapter's Reserve, read
// when the hop happens, so a Reserve set after New is still charged.
type redirectBudget struct{ a *Adapter }

// Reserve implements safehttp.Budget.
func (b redirectBudget) Reserve(ctx context.Context) error {
	if b.a.Reserve == nil {
		return nil
	}
	return b.a.Reserve(ctx)
}

// AllowRevision permits Fetch at one more immutable commit SHA. Tracked mode
// uses it for a version its own scan produced.
func (a *Adapter) AllowRevision(rev string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if isHexSHA(rev) && !slices.Contains(a.extraRevs, rev) {
		a.extraRevs = append(a.extraRevs, rev)
	}
}

func (a *Adapter) revAllowed(rev string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return (a.PinSHA != "" && rev == a.PinSHA) || slices.Contains(a.extraRevs, rev)
}

func (a *Adapter) limit() int {
	if a.MaxBytes > 0 {
		return a.MaxBytes
	}
	return maxBytes
}

// contentsLimit bounds a contents API response: the document base64-encoded
// (4/3, plus a newline every 60 characters) and the JSON around it. The
// decoded document is still held to limit by decodeContents.
func (a *Adapter) contentsLimit() int {
	return a.limit()/3*4 + a.limit()/40 + 4096
}

// Fetch loads path at a commit SHA. etag may be empty. A 304 sets NotModified
// and leaves Content empty so the caller keeps the copy it already verified.
func (a *Adapter) Fetch(ctx context.Context, path, rev, etag string) (Snapshot, error) {
	if a.exhaustedNow() {
		return Snapshot{}, ErrRateLimited
	}
	if err := a.authorize(path, rev); err != nil {
		return Snapshot{}, err
	}
	acl, err := a.visibility(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	endpoint, err := a.contentsURL(path, rev)
	if err != nil {
		return Snapshot{}, err
	}
	body, header, status, err := a.get(ctx, endpoint, etag, a.contentsLimit())
	if errors.Is(err, safehttp.ErrTooLarge) {
		return Snapshot{}, fmt.Errorf("%w: github contents exceed the byte limit", ingestion.ErrContentRejected)
	}
	if err != nil {
		return Snapshot{}, err
	}
	if status == http.StatusNotModified {
		return Snapshot{
			Location:       a.location(path),
			Revision:       rev,
			ETag:           header.Get("ETag"),
			NotModified:    true,
			ACL:            acl,
			Classification: a.classify(path),
		}, nil
	}
	if status == http.StatusNotFound {
		return Snapshot{}, ErrNotFound
	}
	if status != http.StatusOK {
		return Snapshot{}, statusError("github contents", status)
	}
	content, err := decodeContents(body, a.limit())
	if err != nil {
		return Snapshot{}, err
	}
	sum := sha256.Sum256(content)
	return Snapshot{
		Location:       a.location(path),
		Revision:       rev,
		Digest:         "sha256:" + hex.EncodeToString(sum[:]),
		Content:        content,
		ETag:           header.Get("ETag"),
		ACL:            acl,
		Classification: a.classify(path),
	}, nil
}

func (a *Adapter) authorize(path, rev string) error {
	if !isHexSHA(rev) {
		return fmt.Errorf("%w: ref must be a 40-character commit SHA", ErrNotAllowlisted)
	}
	if !a.revAllowed(rev) {
		return fmt.Errorf("%w: ref %s", ErrNotAllowlisted, rev)
	}
	cleaned := path
	if strings.Contains(cleaned, "\\") || strings.Contains(cleaned, "..") || strings.HasPrefix(cleaned, "/") {
		return fmt.Errorf("%w: path %s", ErrNotAllowlisted, path)
	}
	if !hasPrefix(a.Allow.PathPrefixes, cleaned) {
		return fmt.Errorf("%w: path %s", ErrNotAllowlisted, path)
	}
	if a.Allow.Owner == "" || a.Allow.Repo == "" {
		return fmt.Errorf("%w: owner and repo are required", ErrNotAllowlisted)
	}
	return nil
}

func (a *Adapter) contentsURL(path, rev string) (*url.URL, error) {
	base, err := url.Parse(a.base())
	if err != nil {
		return nil, err
	}
	if !schemeAllowed(base) || !a.hostAllowed(base) {
		return nil, fmt.Errorf("%w: base host %s", ErrNotAllowlisted, base.Host)
	}
	ref := &url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(a.Allow.Owner), url.PathEscape(a.Allow.Repo), escapePath(path)),
	}
	q := ref.Query()
	q.Set("ref", rev)
	ref.RawQuery = q.Encode()
	return ref, nil
}

func (a *Adapter) visibility(ctx context.Context) (ACL, error) {
	a.mu.Lock()
	cached := a.repoACL
	a.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}
	base, err := url.Parse(a.base())
	if err != nil {
		return ACL{}, err
	}
	if !schemeAllowed(base) || !a.hostAllowed(base) {
		return ACL{}, fmt.Errorf("%w: base host %s", ErrNotAllowlisted, base.Host)
	}
	endpoint := &url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   fmt.Sprintf("/repos/%s/%s", url.PathEscape(a.Allow.Owner), url.PathEscape(a.Allow.Repo)),
	}
	body, _, status, err := a.get(ctx, endpoint, "", safehttp.ListingMaxBytes)
	if err != nil {
		return ACL{}, listingErr(err)
	}
	if status != http.StatusOK {
		return ACL{}, statusError("github repo", status)
	}
	var payload struct {
		Private    bool   `json:"private"`
		Visibility string `json:"visibility"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ACL{}, fmt.Errorf("github repo: %w", ingestion.ErrUnavailable)
	}
	if payload.Visibility == "" {
		if payload.Private {
			payload.Visibility = "private"
		} else {
			payload.Visibility = "public"
		}
	}
	acl := ACL{Visibility: payload.Visibility, Private: payload.Private}
	a.mu.Lock()
	a.repoACL = &acl
	a.mu.Unlock()
	return acl, nil
}

// get reads one response of at most limit bytes. A larger body is
// safehttp.ErrTooLarge; the caller decides whether that is a per-object
// rejection (content) or a source failure (a listing).
func (a *Adapter) get(ctx context.Context, endpoint *url.URL, etag string, limit int) ([]byte, http.Header, int, error) {
	var lastErr error
	attempts := max(a.MaxRetries+1, 1)
	for try := range attempts {
		if a.Reserve != nil {
			if err := a.Reserve(ctx); err != nil {
				return nil, nil, 0, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			// The error can name the request URL; only a fixed reason leaves.
			return nil, nil, 0, &safehttp.TransportError{Reason: "invalid request"}
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		if a.Token != "" {
			req.Header.Set("Authorization", "Bearer "+a.Token)
		}
		resp, err := a.client().Do(req)
		if err != nil {
			if errors.Is(err, safehttp.ErrNotAllowed) {
				return nil, nil, 0, fmt.Errorf("%w: %w", ErrNotAllowlisted, safehttp.ErrNotAllowed)
			}
			if ctx.Err() != nil {
				return nil, nil, 0, ctx.Err()
			}
			if errors.Is(err, ingestion.ErrBudgetExhausted) {
				// A redirect hop found the request budget spent.
				return nil, nil, 0, ingestion.ErrBudgetExhausted
			}
			// err is a *url.Error naming the full request URL. Only a fixed
			// reason leaves this function.
			lastErr = safehttp.NewTransportError(err)
			if !safehttp.Transient(err) || try == attempts-1 {
				return nil, nil, 0, lastErr
			}
			if err := a.sleep(ctx, akfsource.BackoffDelay(try+1, maxBackoff)); err != nil {
				return nil, nil, 0, err
			}
			continue
		}
		body, readErr := safehttp.ReadCapped(resp, int64(limit))
		_ = resp.Body.Close() // the body is already read or abandoned; a close error changes nothing
		if readErr != nil {
			return nil, nil, resp.StatusCode, readErr
		}
		a.noteRate(resp.Header)
		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && rateLimitSignal(resp.Header, body)) {
			if try == attempts-1 {
				return nil, nil, resp.StatusCode, ErrRateLimited
			}
			if err := a.wait(ctx, resp.Header, try+1); err != nil {
				return nil, nil, resp.StatusCode, err
			}
			continue
		}
		return body, resp.Header.Clone(), resp.StatusCode, nil
	}
	if lastErr == nil {
		lastErr = ErrRateLimited
	}
	return nil, nil, 0, lastErr
}

func (a *Adapter) hostAllowed(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	for _, allowed := range a.Allow.Hosts {
		if strings.EqualFold(allowed, host) || strings.EqualFold(allowed, u.Host) {
			return true
		}
	}
	return false
}

func (a *Adapter) classify(path string) string { return ClassifyPath(a.Allow.ClassByPrefix, path) }

// ClassifyPath is the class of the longest configured prefix that holds path,
// or "secondary" when none does.
func ClassifyPath(byPrefix map[string]string, path string) string {
	best := "secondary"
	bestLen := -1
	for prefix, class := range byPrefix {
		if PathUnder(path, prefix) && len(prefix) > bestLen {
			best = class
			bestLen = len(prefix)
		}
	}
	return best
}

func (a *Adapter) location(path string) string {
	return "github://" + a.Allow.Owner + "/" + a.Allow.Repo + "/" + path
}

func (a *Adapter) base() string {
	if a.BaseURL == "" {
		return defaultBaseURL
	}
	return a.BaseURL
}

// client returns HTTP, or a safehttp client for the allowlisted hosts built
// once on first use. There is no path to an unvetted client.
func (a *Adapter) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fallback == nil {
		a.fallback = safeClient(a.Allow.Hosts, false, redirectBudget{a})
	}
	return a.fallback
}

func (a *Adapter) exhaustedNow() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.exhausted
}

func (a *Adapter) noteRate(h http.Header) {
	if remainingZero(h) {
		a.mu.Lock()
		a.exhausted = true
		a.mu.Unlock()
	}
}

// rateLimitSignal reports whether a 403 is a rate limit rather than a
// denial. A primary limit shows X-RateLimit-Remaining: 0. A secondary or
// abuse limit shows Retry-After or says so in its message. Only a 403 with
// none of these is evidence that access was refused.
func rateLimitSignal(h http.Header, body []byte) bool {
	if remainingZero(h) || h.Get("Retry-After") != "" {
		return true
	}
	msg := strings.ToLower(string(body[:min(len(body), 2048)]))
	return strings.Contains(msg, "rate limit") || strings.Contains(msg, "abuse detection")
}

func remainingZero(h http.Header) bool {
	v := h.Get("X-RateLimit-Remaining")
	return v == "0"
}

// wait honours Retry-After (delta-seconds or an HTTP date, parsed by
// safehttp.RetryAfter), capped at maxBackoff. A missing header falls back to
// exponential backoff for retry attempt (starting at 1), so a secondary rate
// limit without Retry-After is not retried immediately. It returns the
// context error if the wait was cut short.
func (a *Adapter) wait(ctx context.Context, h http.Header, attempt int) error {
	d := akfsource.BackoffDelay(attempt, maxBackoff)
	if h.Get("Retry-After") != "" {
		d = safehttp.RetryAfter(h)
	}
	return a.sleep(ctx, akfsource.CapWait(d, maxBackoff))
}

func (a *Adapter) sleep(ctx context.Context, d time.Duration) error {
	if a.Sleep != nil {
		return a.Sleep(ctx, d)
	}
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// listingErr turns an oversized listing or metadata response into a source
// failure. It is not a content rejection: skipping a listing would skip every
// object in it, so the source stops and its checkpoint stays put.
func listingErr(err error) error {
	if errors.Is(err, safehttp.ErrTooLarge) {
		return fmt.Errorf("%w: %w: %d bytes", ingestion.ErrUnavailable, errListingTooLarge, safehttp.ListingMaxBytes)
	}
	return err
}

// errListingTooLarge marks a listing over the cap. It is not
// safehttp.ErrTooLarge, which the sync reads as a per-object rejection; a
// caller with a smaller fallback (compare falls back to the tree) checks it.
var errListingTooLarge = errors.New("github listing exceeds the listing cap")

// statusError maps an unexpected status to a stable sentinel. A refused
// credential and a transient failure are different outcomes and neither is
// evidence that the object was deleted. A 403 that is not a rate limit (get
// already turned those into ErrRateLimited) is a refusal, not a vanished
// object: as ErrNotFound the sync would skip it and move the cursor past a
// change that an incremental scan never lists again.
//
// A 404 reaching here (the repository check) is not mapped to ErrNotFound:
// callers that read a 404 as a vanished object test for it first.
func statusError(what string, status int) error {
	return ingestion.MapStatus(what, status)
}

// decodeContents reads a contents API response for one file. The answer is
// for an immutable commit, so a response that is not a readable file (a
// directory listing, a symlink or submodule, encoding "none" for a file too
// large for the API, or undecodable content) is a content rejection of that
// object, never a source failure that would hold the checkpoint for good.
func decodeContents(body []byte, limit int) ([]byte, error) {
	if trimmed := strings.TrimSpace(string(body[:min(len(body), 64)])); strings.HasPrefix(trimmed, "[") {
		return nil, fmt.Errorf("%w: github contents is a directory", ingestion.ErrContentRejected)
	}
	var payload struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		Size     int    `json:"size"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("github contents: %w", ingestion.ErrUnavailable)
	}
	if payload.Type != "" && payload.Type != "file" {
		return nil, fmt.Errorf("%w: github contents type %s", ingestion.ErrContentRejected, safeWord(payload.Type))
	}
	if payload.Size > limit {
		return nil, fmt.Errorf("%w: github contents size %d", ingestion.ErrContentRejected, payload.Size)
	}
	if payload.Encoding != "" && payload.Encoding != "base64" {
		return nil, fmt.Errorf("%w: github contents encoding %s", ingestion.ErrContentRejected, safeWord(payload.Encoding))
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(payload.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("%w: github contents encoding", ingestion.ErrContentRejected)
	}
	if len(decoded) > limit {
		return nil, fmt.Errorf("%w: github contents decoded size %d", ingestion.ErrContentRejected, len(decoded))
	}
	return decoded, nil
}

// safeWord keeps a provider-supplied enum short and plain before it goes
// into an error that may be stored.
func safeWord(s string) string {
	if len(s) > 20 {
		s = s[:20]
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && r != '_' && r != '-' {
			return "other"
		}
	}
	return s
}

func schemeAllowed(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	return u.Scheme == "http" && (host == "127.0.0.1" || host == "localhost")
}

func isHexSHA(rev string) bool {
	if len(rev) != 40 {
		return false
	}
	for _, r := range rev {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

func hasPrefix(prefixes []string, path string) bool {
	for _, prefix := range prefixes {
		if PathUnder(path, prefix) {
			return true
		}
	}
	return false
}

// PathUnder reports whether a repository path is covered by an allow-path
// prefix on a segment boundary: the path equals the prefix, or the prefix
// ends with "/" and starts the path, or the path continues the prefix with
// "/". So "docs" covers "docs" and "docs/a.md" but not "docs-internal/a.md".
// An empty prefix covers nothing.
func PathUnder(path, prefix string) bool {
	if prefix == "" || path == "" {
		return false
	}
	if dir, ok := strings.CutSuffix(prefix, "/"); ok {
		return path == dir || strings.HasPrefix(path, prefix)
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
