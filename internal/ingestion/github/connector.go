package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// ConnectorConfig configures a GitHub SourceConnector. Exactly one of PinSHA
// and TrackedRef is set.
type ConnectorConfig struct {
	SourceID     string
	Owner, Repo  string
	PinSHA       string
	TrackedRef   string
	Hosts        []string
	BaseURL      string
	Token        string `json:"-"`
	PathPrefixes []string
	// Paths are the files a pinned source names. FetchPinned reads them at
	// PinSHA.
	Paths         []string
	ClassByPrefix map[string]string
	MaxBytes      int
	// MaxEntries bounds one tree listing or compare. A larger repository is
	// scanned partially and never used to infer deletion.
	MaxEntries int
	Budget     ingestion.Budget
	// AllowLoopback is for local fixtures only.
	AllowLoopback bool
	Sleep         func(context.Context, time.Duration) error
	Now           func() time.Time
	// HTTP overrides the transport in tests.
	HTTP *http.Client
}

// String implements fmt.Stringer without the token.
func (c ConnectorConfig) String() string {
	return ingestion.Redacted("github.ConnectorConfig", c.SourceID, c.Token)
}

// GoString implements fmt.GoStringer without the token.
func (c ConnectorConfig) GoString() string { return c.String() }

// Connector implements ingestion.SourceConnector over the GitHub REST API. It
// is read-only. Pinned mode only ever names the pin. Tracked mode resolves the
// configured ref to a commit SHA once per scan and fetches by immutable SHA.
type Connector struct {
	cfg ConnectorConfig
	a   *Adapter
}

// compareFileCeiling is the most files the compare API returns for a whole
// comparison. The file list comes only on the first page of the (commit)
// pagination, so a diff that reaches the ceiling may be incomplete.
const compareFileCeiling = 300

// NewConnector builds a connector. It performs no network call.
func NewConnector(cfg ConnectorConfig) *Connector {
	a := newAdapter(Allowlist{
		Hosts: cfg.Hosts, Owner: cfg.Owner, Repo: cfg.Repo, PathPrefixes: cfg.PathPrefixes, ClassByPrefix: cfg.ClassByPrefix,
	}, cfg.PinSHA)
	if cfg.BaseURL != "" {
		a.BaseURL = cfg.BaseURL
	}
	a.Token, a.MaxBytes, a.Sleep = cfg.Token, cfg.MaxBytes, cfg.Sleep
	if cfg.Budget != nil {
		a.Reserve = cfg.Budget.Reserve
	}
	a.HTTP = cfg.HTTP
	if a.HTTP == nil {
		a.HTTP = safeClient(cfg.Hosts, cfg.AllowLoopback, redirectBudget{a})
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = 2000
	}
	return &Connector{cfg: cfg, a: a}
}

func (c *Connector) now() time.Time { return ingestion.UTCNow(c.cfg.Now) }

func (c *Connector) tracked() bool { return c.cfg.TrackedRef != "" }

func (c *Connector) apiURL(path string, q url.Values) (*url.URL, error) {
	base, err := url.Parse(c.a.base())
	if err != nil {
		return nil, err
	}
	if !schemeAllowed(base) || !c.a.hostAllowed(base) {
		return nil, fmt.Errorf("%w: base host", ErrNotAllowlisted)
	}
	u := &url.URL{Scheme: base.Scheme, Host: base.Host, Path: "/repos/" + url.PathEscape(c.cfg.Owner) + "/" + url.PathEscape(c.cfg.Repo) + path}
	if q != nil {
		u.RawQuery = q.Encode()
	}
	return u, nil
}

// getJSON reads a listing or metadata response under
// safehttp.ListingMaxBytes, not the per-document cap: a recursive tree or a
// compare grows with the repository.
func (c *Connector) getJSON(ctx context.Context, u *url.URL, into any) (int, error) {
	body, _, status, err := c.a.get(ctx, u, "", safehttp.ListingMaxBytes)
	if err != nil {
		return status, listingErr(err)
	}
	switch status {
	case http.StatusOK:
		if into != nil {
			if err := json.Unmarshal(body, into); err != nil {
				return status, fmt.Errorf("github response: %w", ingestion.ErrUnavailable)
			}
		}
		return status, nil
	case http.StatusNotFound:
		return status, ErrNotFound
	}
	return status, statusError("github api", status)
}

// resolve turns the tracked ref into a commit SHA. It is called once per scan.
func (c *Connector) resolve(ctx context.Context) (string, error) {
	u, err := c.apiURL("/commits/"+escapePath(c.cfg.TrackedRef), nil)
	if err != nil {
		return "", err
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if _, err := c.getJSON(ctx, u, &out); err != nil {
		return "", err
	}
	if !isHexSHA(out.SHA) {
		return "", fmt.Errorf("github ref did not resolve to a commit: %w", ingestion.ErrUnavailable)
	}
	return out.SHA, nil
}

func (c *Connector) allowedPath(path string) bool {
	if path == "" || strings.Contains(path, "\\") || strings.Contains(path, "..") || strings.HasPrefix(path, "/") {
		return false
	}
	return hasPrefix(c.cfg.PathPrefixes, path)
}

func (c *Connector) change(path, version string, kind ingestion.ChangeKind, detail, contentID string) ingestion.Change {
	return ingestion.Change{SourceID: c.cfg.SourceID, Location: c.a.location(path), Version: version, Kind: kind, ObservedAt: c.now(), Detail: detail, ContentID: contentID}
}

// Discover implements ingestion.SourceConnector. Cursor forms:
//
//	""            first scan: resolve the ref, then list the tree at that commit
//	"at:A"        last completed scan at commit A: diff A against the new head
//	"tree:B:N"    listing the tree at commit B from entry N
//	"cmpo:A:B:N"  comparing A with B, from changed file N
//	"cmp:A:B:P"   an older compare cursor; restarts the compare at file 0
func (c *Connector) Discover(ctx context.Context, scope ingestion.Scope, cursor ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	if limit <= 0 || limit > c.cfg.MaxEntries {
		limit = c.cfg.MaxEntries
	}
	if !c.tracked() {
		return c.discoverPinned(scope, cursor), nil
	}
	parts := strings.Split(string(cursor), ":")
	switch {
	case cursor == "":
		head, err := c.resolve(ctx)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		return c.listTree(ctx, head, 0, limit)
	case parts[0] == "at" && len(parts) == 2 && isHexSHA(parts[1]):
		head, err := c.resolve(ctx)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		if head == parts[1] {
			return ingestion.ChangePage{Next: ingestion.Cursor("at:" + head), Head: head}, nil
		}
		return c.compare(ctx, parts[1], head, 0, limit)
	case parts[0] == "tree" && len(parts) == 3 && isHexSHA(parts[1]):
		off, err := strconv.Atoi(parts[2])
		if err != nil || off < 0 {
			return ingestion.ChangePage{}, fmt.Errorf("%w: cursor", ErrNotAllowlisted)
		}
		return c.listTree(ctx, parts[1], off, limit)
	case (parts[0] == "cmp" || parts[0] == "cmpo") && len(parts) == 4 && isHexSHA(parts[1]) && isHexSHA(parts[2]):
		off, err := strconv.Atoi(parts[3])
		if err != nil || off < 0 {
			return ingestion.ChangePage{}, fmt.Errorf("%w: cursor", ErrNotAllowlisted)
		}
		if parts[0] == "cmp" {
			// The old cursor counted compare pages, which never paged
			// files. Re-reading from the first file is safe: an
			// unchanged upsert is skipped.
			off = 0
		}
		return c.compare(ctx, parts[1], parts[2], off, limit)
	}
	return ingestion.ChangePage{}, fmt.Errorf("%w: cursor", ErrNotAllowlisted)
}

func (c *Connector) discoverPinned(scope ingestion.Scope, cursor ingestion.Cursor) ingestion.ChangePage {
	done := ingestion.Cursor("pinned:" + c.cfg.PinSHA)
	if cursor == done {
		return ingestion.ChangePage{Next: done, Head: c.cfg.PinSHA}
	}
	var changes []ingestion.Change
	for _, root := range scope.Roots {
		if c.allowedPath(root) {
			changes = append(changes, c.change(root, c.cfg.PinSHA, ingestion.ChangeUpsert, "", c.cfg.PinSHA))
		}
	}
	return ingestion.ChangePage{Changes: changes, Next: done, Head: c.cfg.PinSHA}
}

type treeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

func (c *Connector) listTree(ctx context.Context, head string, offset, limit int) (ingestion.ChangePage, error) {
	u, err := c.apiURL("/git/trees/"+url.PathEscape(head), url.Values{"recursive": {"1"}})
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	var tree struct {
		Truncated bool        `json:"truncated"`
		Tree      []treeEntry `json:"tree"`
	}
	if _, err := c.getJSON(ctx, u, &tree); err != nil {
		return ingestion.ChangePage{}, err
	}
	var files []treeEntry
	for _, e := range tree.Tree {
		if e.Type == "blob" && c.allowedPath(e.Path) {
			files = append(files, e)
		}
	}
	slices.SortFunc(files, func(a, b treeEntry) int { return strings.Compare(a.Path, b.Path) })
	if len(files) > c.cfg.MaxEntries {
		files, tree.Truncated = files[:c.cfg.MaxEntries], true
	}
	if offset > len(files) {
		offset = len(files)
	}
	end := min(offset+limit, len(files))
	page := ingestion.ChangePage{Head: head, Full: true, ListsAll: !tree.Truncated}
	if tree.Truncated {
		page.Flag = ingestion.FlagTreeTruncated
	}
	for _, e := range files[offset:end] {
		page.Changes = append(page.Changes, c.change(e.Path, head, ingestion.ChangeUpsert, "", e.SHA))
	}
	if end < len(files) {
		page.More, page.Next = true, ingestion.Cursor(fmt.Sprintf("tree:%s:%d", head, end))
		return page, nil
	}
	page.Next = ingestion.Cursor("at:" + head)
	return page, nil
}

// compare lists the files changed between from and to, starting at changed
// file offset. The compare API returns the file list once, on the first page,
// holding at most compareFileCeiling files for the whole comparison, so every
// call reads that first page and pages through its files locally. A list that
// reaches the ceiling may be incomplete, and a missed removal would stay
// active evidence, so it falls back to a full rescan, as does a compare
// response larger than the listing cap.
func (c *Connector) compare(ctx context.Context, from, to string, offset, limit int) (ingestion.ChangePage, error) {
	rescan := ingestion.ChangePage{Head: to, Flag: ingestion.FlagNonFastForward, More: true, Next: ingestion.Cursor("tree:" + to + ":0")}
	u, err := c.apiURL("/compare/"+url.PathEscape(from)+"..."+url.PathEscape(to), url.Values{"per_page": {"100"}, "page": {"1"}})
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	var cmp struct {
		Status string `json:"status"`
		Files  []struct {
			Filename string `json:"filename"`
			Previous string `json:"previous_filename"`
			Status   string `json:"status"`
			SHA      string `json:"sha"`
		} `json:"files"`
	}
	status, err := c.getJSON(ctx, u, &cmp)
	if errors.Is(err, ErrNotFound) || status == http.StatusUnprocessableEntity {
		// The old commit is gone (force push or garbage collection).
		return rescan, nil
	}
	if errors.Is(err, errListingTooLarge) {
		// Fewer than compareFileCeiling files can still pass the listing
		// cap (long patches). The range would never shrink and the
		// checkpoint would never move, so rescan the tree instead.
		rescan.Flag = ingestion.FlagDiffTruncated
		return rescan, nil
	}
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	if cmp.Status == "diverged" || cmp.Status == "behind" {
		return rescan, nil
	}
	if len(cmp.Files) >= compareFileCeiling {
		rescan.Flag = ingestion.FlagDiffTruncated
		return rescan, nil
	}
	if offset > len(cmp.Files) {
		offset = len(cmp.Files)
	}
	page := ingestion.ChangePage{Head: to}
	for i, f := range cmp.Files[offset:] {
		if len(page.Changes) >= limit {
			page.More, page.Next = true, ingestion.Cursor(fmt.Sprintf("cmpo:%s:%s:%d", from, to, offset+i))
			return page, nil
		}
		switch f.Status {
		case "removed":
			if c.allowedPath(f.Filename) {
				page.Changes = append(page.Changes, c.change(f.Filename, to, ingestion.ChangeDelete, "removed", ""))
			}
		case "renamed":
			if f.Previous != "" && c.allowedPath(f.Previous) {
				page.Changes = append(page.Changes, c.change(f.Previous, to, ingestion.ChangeDelete, "renamed-from", ""))
			}
			if c.allowedPath(f.Filename) {
				page.Changes = append(page.Changes, c.change(f.Filename, to, ingestion.ChangeUpsert, "renamed-to", f.SHA))
			}
		case "added", "modified", "changed", "copied":
			if c.allowedPath(f.Filename) {
				page.Changes = append(page.Changes, c.change(f.Filename, to, ingestion.ChangeUpsert, "", f.SHA))
			}
		}
	}
	page.Next = ingestion.Cursor("at:" + to)
	return page, nil
}

func (c *Connector) pathOf(location string) (string, error) {
	prefix := "github://" + c.cfg.Owner + "/" + c.cfg.Repo + "/"
	path, ok := strings.CutPrefix(location, prefix)
	if !ok || !c.allowedPath(path) {
		return "", ErrNotAllowlisted
	}
	return path, nil
}

// Fetch implements ingestion.SourceConnector. The version must be a commit SHA:
// the pin, or a commit a scan of this source produced.
func (c *Connector) Fetch(ctx context.Context, ref ingestion.ImmutableSourceRef) (ingestion.Snapshot, error) {
	path, err := c.pathOf(ref.Location)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	if c.tracked() {
		c.a.AllowRevision(ref.Version)
	}
	snap, err := c.a.Fetch(ctx, path, ref.Version, "")
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	clean, original, digest, err := ingestion.Sanitize(snap.Content, c.limit())
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	return ingestion.Snapshot{
		SourceID: c.cfg.SourceID, Location: snap.Location, Version: ref.Version, Content: clean, Digest: digest, OriginalDigest: original,
		Metadata:       map[string]string{"visibility": snap.ACL.Visibility, "etag": snap.ETag},
		Classification: snap.Classification,
		Permission:     ingestion.PermissionState{Status: ingestion.PermissionGranted, Proof: ingestion.ProofProvider, CheckedAt: c.now(), Code: "ok"},
		FetchedAt:      c.now(),
	}, nil
}

func (c *Connector) limit() int {
	if c.cfg.MaxBytes > 0 {
		return c.cfg.MaxBytes
	}
	return maxBytes
}

// Metadata implements ingestion.SourceConnector.
func (c *Connector) Metadata(ctx context.Context, ref ingestion.SourceRef) (ingestion.Metadata, error) {
	path, err := c.pathOf(ref.Location)
	if err != nil {
		return ingestion.Metadata{}, err
	}
	rev := c.cfg.PinSHA
	if c.tracked() {
		if rev, err = c.resolve(ctx); err != nil {
			return ingestion.Metadata{}, err
		}
		c.a.AllowRevision(rev)
	}
	endpoint, err := c.a.contentsURL(path, rev)
	if err != nil {
		return ingestion.Metadata{}, err
	}
	var meta struct {
		Type string `json:"type"`
		Size int64  `json:"size"`
	}
	if _, err := c.getJSON(ctx, endpoint, &meta); err != nil {
		return ingestion.Metadata{}, err
	}
	return ingestion.Metadata{Location: ref.Location, Version: rev, Kind: meta.Type, Size: meta.Size}, nil
}

// Permissions implements ingestion.SourceConnector. GitHub access is a
// property of the repository, so every object answers the same way. A refused
// or hidden repository is a confirmed denial. A network or server failure is
// unknown, never a denial and never a deletion.
func (c *Connector) Permissions(ctx context.Context, ref ingestion.SourceRef) (ingestion.PermissionState, error) {
	if _, err := c.pathOf(ref.Location); err != nil && ref.Location != "" {
		return ingestion.PermissionState{}, err
	}
	u, err := c.apiURL("", nil)
	if err != nil {
		return ingestion.PermissionState{}, err
	}
	status, err := c.getJSON(ctx, u, nil)
	state := ingestion.PermissionState{CheckedAt: c.now()}
	// Transient and local failures come first: get reports a rate-limited 403
	// as status 403 with ErrRateLimited, and a limit is never a denial (two
	// denials in a row purge the source's evidence). Only the error getJSON
	// builds for the response itself (ErrNotFound, or ErrUnauthorized for a
	// plain 403) is read as the provider's answer. A policy refusal is local
	// and is returned as well.
	switch {
	case err == nil:
		state.Status, state.Proof, state.Code = ingestion.PermissionGranted, ingestion.ProofProvider, "ok"
		return state, nil
	case errors.Is(err, ingestion.ErrNotAllowlisted):
		return state, err
	}
	denied := errors.Is(err, ErrNotFound) || (status == http.StatusForbidden && errors.Is(err, ingestion.ErrUnauthorized))
	return ingestion.ClassifyPermission(state, err, denied)
}

var _ ingestion.SourceConnector = (*Connector)(nil)
var _ akfsource.Connector = (*Connector)(nil)
var _ akfsource.PinnedFetcher = (*Connector)(nil)

// PinnedRequests is one visibility request plus one request per path.
func (c *Connector) PinnedRequests() int { return 1 + len(c.cfg.Paths) }

// FetchPinned reads each configured path at the pin, for an investigation
// of a pinned source. Every request, including the repository visibility
// check, retries and redirects, reserves the budget first. It returns the same
// sanitised bytes and digest as a sync of the same version, so the two agree
// on the stored version.
func (c *Connector) FetchPinned(ctx context.Context) ([]akfsource.Pinned, error) {
	out := make([]akfsource.Pinned, 0, len(c.cfg.Paths))
	for _, path := range c.cfg.Paths {
		snap, err := c.Fetch(ctx, ingestion.ImmutableSourceRef{SourceID: c.cfg.SourceID, Location: c.a.location(path), Version: c.cfg.PinSHA})
		if err != nil {
			return nil, fmt.Errorf("fetch %s: %w", path, err)
		}
		out = append(out, akfsource.Pinned{Location: snap.Location, Version: snap.Version, Digest: snap.Digest, Content: snap.Content})
	}
	return out, nil
}
