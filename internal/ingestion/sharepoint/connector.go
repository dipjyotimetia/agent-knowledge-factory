// Package sharepoint reads a SharePoint site through Microsoft Graph.
// It is read-only. It lists document libraries with delta queries and site
// pages, pins drive items by etag, and maps Graph permission principals to
// workspace authz tags. Text is extracted from pages, docx and pdf only,
// and only inside a byte cap. Other files are ignored.
package sharepoint

import (
	"context"
	"crypto/sha256"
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

// ConnectorConfig is the resolved, non-logged configuration. Token is the
// client secret or the certificate PEM. It must not be logged.
type ConnectorConfig struct {
	SourceID      string
	BaseURL       string
	Token         string `json:"-"`
	TenantID      string
	ClientID      string
	SiteID        string
	SiteHost      string
	SitePath      string
	Auth          string
	Hosts         []string
	DriveIDs      []string
	MaxBytes      int
	Budget        ingestion.Budget
	AllowLoopback bool
	// FullScanEvery is the longest time between full scans. A delta scan
	// returns only items Graph lists as changed, and a permission-only change
	// is not guaranteed to be among them, so a full scan re-reads every
	// item's permissions and refreshes its authz tags. Zero means
	// DefaultFullScanEvery.
	FullScanEvery time.Duration
	Sleep         func(context.Context, time.Duration) error
	Now           func() time.Time
}

// String implements fmt.Stringer without the token.
func (c ConnectorConfig) String() string {
	return ingestion.Redacted("sharepoint.ConnectorConfig", c.SourceID, c.Token)
}

// GoString implements fmt.GoStringer without the token.
func (c ConnectorConfig) GoString() string { return c.String() }

// DefaultFullScanEvery bounds how long an unchanged item can keep authz tags
// from before a permission-only change.
const DefaultFullScanEvery = 24 * time.Hour

// Connector implements the source contract for one SharePoint site. It is
// safe for concurrent use: mu guards the cached token, the resolved site id
// and drive set, and the per-host download clients; tokenMu is held only
// while a new token is fetched.
type Connector struct {
	cfg ConnectorConfig
	// http reads Graph JSON (listings, item metadata, site pages) under
	// safehttp.ListingMaxBytes. File bytes are read by download under
	// MaxBytes.
	http *safehttp.Client
	// login is the token authority host and graph the Graph host the token
	// is scoped to.
	login string
	graph string

	// tokenMu serialises token requests; see authorize.
	tokenMu sync.Mutex

	mu     sync.Mutex
	token  string
	exp    time.Time
	siteID string // resolved site id; cfg.SiteID is never written after New
	drives map[string]bool
	// downloads caches one capped client per download host.
	downloads map[string]*safehttp.Client
}

// NewConnector builds a connector. It performs no network call.
func NewConnector(cfg ConnectorConfig) (*Connector, error) {
	if cfg.TenantID == "" || cfg.ClientID == "" || cfg.Token == "" {
		return nil, fmt.Errorf("%w: sharepoint credential", ingestion.ErrUnauthorized)
	}
	if cfg.SiteID == "" && (cfg.SiteHost == "" || cfg.SitePath == "") {
		return nil, fmt.Errorf("%w: sharepoint site", ingestion.ErrNotAllowlisted)
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://graph.microsoft.com/v1.0"
	}
	login, graph, err := authority(cfg.BaseURL, cfg.AllowLoopback)
	if err != nil {
		return nil, err
	}
	if len(cfg.Hosts) == 0 {
		cfg.Hosts = []string{graph, login}
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 1 << 20
	}
	if cfg.Auth == "" {
		cfg.Auth = "client_secret"
	}
	if cfg.FullScanEvery <= 0 {
		cfg.FullScanEvery = DefaultFullScanEvery
	}
	client := safehttp.New(safehttp.Policy{
		Hosts: cfg.Hosts, AllowLoopback: cfg.AllowLoopback, MaxBytes: safehttp.ListingMaxBytes,
		Budget: cfg.Budget, Sleep: cfg.Sleep, MaxRetries: 2,
	})
	return &Connector{cfg: cfg, http: client, login: login, graph: graph, siteID: cfg.SiteID}, nil
}

func (c *Connector) now() time.Time { return ingestion.UTCNow(c.cfg.Now) }

type syncCursor struct {
	Drives map[string]string `json:"drives,omitempty"`
	Order  []string          `json:"order,omitempty"`
	Index  int               `json:"i,omitempty"`
	Next   string            `json:"next,omitempty"`
	Offset int               `json:"offset,omitempty"`
	Pages  string            `json:"pages,omitempty"`
	Phase  string            `json:"phase,omitempty"`
	Full   bool              `json:"full,omitempty"`
	// FullAt is when the last full scan completed, in unix seconds.
	FullAt int64 `json:"full_at,omitempty"`
}

// scanStart reports a cursor that sits between two scans.
func (st syncCursor) scanStart() bool {
	return st.Phase == "drives" && st.Index == 0 && st.Next == "" && st.Offset == 0 && len(st.Order) == 0 && st.Pages == ""
}

// done is the cursor after a scan completes. It keeps the drive delta links
// and records the time of a full scan.
func (c *Connector) done(st syncCursor) syncCursor {
	out := syncCursor{Drives: st.Drives, FullAt: st.FullAt}
	if st.Full {
		out.FullAt = c.now().Unix()
	}
	return out
}

func decodeCursor(raw ingestion.Cursor) (syncCursor, error) {
	if raw == "" {
		return syncCursor{Drives: map[string]string{}, Phase: "drives", Full: true}, nil
	}
	if len(raw) > 16000 {
		return syncCursor{}, fmt.Errorf("%w: cursor", ingestion.ErrUnavailable)
	}
	var st syncCursor
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return syncCursor{}, fmt.Errorf("%w: cursor", ingestion.ErrUnavailable)
	}
	if st.Drives == nil {
		st.Drives = map[string]string{}
	}
	if st.Phase == "" {
		st.Phase = "drives"
	}
	return st, nil
}

func encodeCursor(st syncCursor) (ingestion.Cursor, error) {
	raw, err := json.Marshal(st)
	if err != nil || len(raw) > 16000 {
		return "", fmt.Errorf("%w: cursor", ingestion.ErrUnavailable)
	}
	return ingestion.Cursor(raw), nil
}

// Discover lists drive delta pages and then site pages. The cursor advances
// only when the caller commits the page.
func (c *Connector) Discover(ctx context.Context, _ ingestion.Scope, cursor ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	limit = akfsource.ClampPage(limit, 50, 200)
	st, err := decodeCursor(cursor)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	if !st.Full && st.scanStart() && c.now().Sub(time.Unix(st.FullAt, 0)) >= c.cfg.FullScanEvery {
		// Drop the delta links so every drive is listed whole: each item's
		// permissions are read again and a narrowed ACL moves its content id.
		// A cursor from before FullAt existed reads as due.
		st = syncCursor{Drives: map[string]string{}, Phase: "drives", Full: true}
	}
	if err := c.authorize(ctx); err != nil {
		return ingestion.ChangePage{}, err
	}
	site, err := c.resolveSite(ctx)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	if st.Phase == "pages" {
		return c.discoverPages(ctx, site, st, limit)
	}
	return c.discoverDrives(ctx, site, st, limit)
}

func (c *Connector) discoverDrives(ctx context.Context, site string, st syncCursor, limit int) (ingestion.ChangePage, error) {
	if len(st.Order) == 0 {
		drives, err := c.listDrives(ctx, site)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		st.Order = drives
	}
	if st.Index >= len(st.Order) {
		st.Phase = "pages"
		next, err := encodeCursor(st)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		return ingestion.ChangePage{Next: next, More: true, Full: st.Full}, nil
	}
	drive := st.Order[st.Index]
	link := st.Next
	if link == "" {
		link = c.deltaStart(drive, st.Drives[drive])
	}
	if err := c.allowLink(link); err != nil {
		return ingestion.ChangePage{}, err
	}
	body, status, err := c.get(ctx, link)
	if err == nil && status == http.StatusGone && (st.Next != "" || st.Drives[drive] != "") {
		// The delta token aged out (resyncRequired) or the drive was reset.
		// Restart the whole scan as a full listing so no drive is left on a
		// dead link and absent items are inferred from complete listings.
		next, encErr := encodeCursor(syncCursor{Drives: map[string]string{}, Phase: "drives", Full: true})
		if encErr != nil {
			return ingestion.ChangePage{}, encErr
		}
		return ingestion.ChangePage{Next: next, More: true, Full: true}, nil
	}
	if err != nil || status != http.StatusOK {
		return ingestion.ChangePage{}, graphErr(status, err)
	}
	var page struct {
		Value []driveItem `json:"value"`
		Next  string      `json:"@odata.nextLink"`
		Delta string      `json:"@odata.deltaLink"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return ingestion.ChangePage{}, fmt.Errorf("%w: graph page", ingestion.ErrUnavailable)
	}
	out := ingestion.ChangePage{Full: st.Full}
	skipped := 0
	for _, item := range page.Value {
		if skipped < st.Offset {
			skipped++
			continue
		}
		if len(out.Changes) >= limit {
			st.Offset = skipped
			out.More = true
			next, err := encodeCursor(st)
			if err != nil {
				return ingestion.ChangePage{}, err
			}
			out.Next = next
			return out, nil
		}
		skipped++
		ch, ok, err := c.itemChange(ctx, drive, item)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		if ok {
			out.Changes = append(out.Changes, ch)
		}
	}
	st.Offset = 0
	switch {
	case page.Next != "":
		if err := c.allowLink(page.Next); err != nil {
			return ingestion.ChangePage{}, err
		}
		st.Next = page.Next
		out.More = true
	case page.Delta != "":
		if err := c.allowLink(page.Delta); err != nil {
			return ingestion.ChangePage{}, err
		}
		st.Drives[drive] = page.Delta
		st.Next = ""
		st.Index++
		out.More = true
		if st.Index >= len(st.Order) {
			st.Phase = "pages"
		}
	default:
		return ingestion.ChangePage{}, fmt.Errorf("%w: delta link", ingestion.ErrUnavailable)
	}
	next, err := encodeCursor(st)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	out.Next = next
	if st.Phase == "pages" && st.Next == "" {
		out.More = true
	}
	return out, nil
}

func (c *Connector) discoverPages(ctx context.Context, site string, st syncCursor, limit int) (ingestion.ChangePage, error) {
	link := st.Next
	if link == "" {
		link = c.cfg.BaseURL + "/sites/" + url.PathEscape(site) + "/pages"
	}
	if err := c.allowLink(link); err != nil {
		return ingestion.ChangePage{}, err
	}
	body, status, err := c.get(ctx, link)
	if status == http.StatusNotFound {
		next, encErr := encodeCursor(c.done(st))
		if encErr != nil {
			return ingestion.ChangePage{}, encErr
		}
		// A 404 can be a site without pages or a moved or withdrawn site. It
		// is not a listing, so the scan does not claim it listed everything:
		// a known page missing from it must not be inferred deleted.
		return ingestion.ChangePage{Next: next, More: false, Full: st.Full, ListsAll: false}, nil
	}
	if err != nil || status != http.StatusOK {
		return ingestion.ChangePage{}, graphErr(status, err)
	}
	var page struct {
		Value []sitePageRef `json:"value"`
		Next  string        `json:"@odata.nextLink"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return ingestion.ChangePage{}, fmt.Errorf("%w: pages", ingestion.ErrUnavailable)
	}
	out := ingestion.ChangePage{Full: st.Full}
	// Like the drive path, a response with more entries than limit is
	// resumed at an offset into the same link, so no page is dropped (and
	// then inferred deleted by a full scan).
	skipped := 0
	for _, p := range page.Value {
		if skipped < st.Offset {
			skipped++
			continue
		}
		if len(out.Changes) >= limit {
			st.Offset = skipped
			st.Next = link
			out.More = true
			next, err := encodeCursor(st)
			if err != nil {
				return ingestion.ChangePage{}, err
			}
			out.Next = next
			return out, nil
		}
		skipped++
		version := p.ETag
		if version == "" {
			version = p.Modified
		}
		if p.ID == "" || version == "" {
			continue
		}
		out.Changes = append(out.Changes, ingestion.Change{
			SourceID: c.cfg.SourceID, Location: pageLocation(site, p.ID), Version: version,
			Kind: ingestion.ChangeUpsert, ObservedAt: c.now(), ContentID: version,
		})
	}
	st.Offset = 0
	if page.Next != "" {
		if err := c.allowLink(page.Next); err != nil {
			return ingestion.ChangePage{}, err
		}
		st.Next = page.Next
		out.More = true
		next, err := encodeCursor(st)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		out.Next = next
		return out, nil
	}
	next, err := encodeCursor(c.done(st))
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	out.Next = next
	out.ListsAll = st.Full
	return out, nil
}

func (c *Connector) itemChange(ctx context.Context, drive string, item driveItem) (ingestion.Change, bool, error) {
	if item.ID == "" {
		return ingestion.Change{}, false, nil
	}
	loc := itemLocation(drive, item.ID)
	version := item.ETag
	if version == "" {
		version = item.Modified
	}
	if version == "" {
		version = item.ID
	}
	if item.Deleted != nil {
		return ingestion.Change{SourceID: c.cfg.SourceID, Location: loc, Version: version, Kind: ingestion.ChangeDelete, ObservedAt: c.now(), Detail: "deleted"}, true, nil
	}
	if item.Folder != nil || !textFile(item) {
		return ingestion.Change{}, false, nil
	}
	// The permission set is part of the content identity. A permission-only
	// change leaves the eTag alone, so without this the object would be
	// skipped as unchanged and keep its old, possibly wider, authz tags.
	tags, err := c.itemTags(ctx, drive, item.ID)
	switch {
	case errors.Is(err, ingestion.ErrNotFound):
		return ingestion.Change{}, false, nil
	case err != nil:
		return ingestion.Change{}, false, err
	}
	return ingestion.Change{SourceID: c.cfg.SourceID, Location: loc, Version: version, Kind: ingestion.ChangeUpsert, ObservedAt: c.now(), ContentID: aclContentID(version, tags)}, true, nil
}

// aclContentID is version plus a short stable digest of the sorted, deduped
// permission principals. The version itself stays the provider's pin.
func aclContentID(version string, tags []string) string {
	sorted := slices.Clone(tags)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return version + "#acl-" + hex.EncodeToString(sum[:6])
}

// Fetch pins one drive item or one site page. A moved etag is not a deletion.
func (c *Connector) Fetch(ctx context.Context, ref ingestion.ImmutableSourceRef) (ingestion.Snapshot, error) {
	if err := c.checkLocation(ctx, ref.Location); err != nil {
		return ingestion.Snapshot{}, err
	}
	if err := c.authorize(ctx); err != nil {
		return ingestion.Snapshot{}, err
	}
	site, err := c.resolveSite(ctx)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	if strings.Contains(ref.Location, "/pages/") {
		return c.fetchPage(ctx, site, ref)
	}
	return c.fetchItem(ctx, ref)
}

func (c *Connector) fetchItem(ctx context.Context, ref ingestion.ImmutableSourceRef) (ingestion.Snapshot, error) {
	drive, item, err := parseItem(ref.Location)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	body, status, err := c.get(ctx, c.cfg.BaseURL+"/drives/"+url.PathEscape(drive)+"/items/"+url.PathEscape(item))
	if err != nil || status != http.StatusOK {
		return ingestion.Snapshot{}, objectErr(status, err)
	}
	var got driveItem
	if err := json.Unmarshal(body, &got); err != nil {
		return ingestion.Snapshot{}, fmt.Errorf("%w: item", ingestion.ErrUnavailable)
	}
	if got.ETag != "" && got.ETag != ref.Version {
		return ingestion.Snapshot{}, ingestion.ErrVersionMoved
	}
	if got.DownloadURL == "" {
		// Graph returns no download URL for some items (for example a file
		// the app cannot download). That is a property of this version, so
		// it is a per-object reject, not an outage that would hold the
		// checkpoint for every later run.
		return ingestion.Snapshot{}, fmt.Errorf("%w: no download url", ingestion.ErrContentRejected)
	}
	raw, err := c.download(ctx, got.DownloadURL)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	text, err := extractFile(got.Name, mimeOf(got), raw, c.cfg.MaxBytes)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	return c.snapshot(ctx, ref, text, map[string]string{"name": got.Name, "etag": got.ETag}, drive, item)
}

func (c *Connector) fetchPage(ctx context.Context, site string, ref ingestion.ImmutableSourceRef) (ingestion.Snapshot, error) {
	pageID := ref.Location[strings.LastIndex(ref.Location, "/")+1:]
	link := c.cfg.BaseURL + "/sites/" + url.PathEscape(site) + "/pages/" + url.PathEscape(pageID) + "/microsoft.graph.sitePage?$expand=canvasLayout"
	body, status, err := c.get(ctx, link)
	if err != nil || status != http.StatusOK {
		return ingestion.Snapshot{}, objectErr(status, err)
	}
	var page sitePage
	if err := json.Unmarshal(body, &page); err != nil {
		return ingestion.Snapshot{}, fmt.Errorf("%w: page", ingestion.ErrUnavailable)
	}
	if page.ETag != "" && page.ETag != ref.Version {
		return ingestion.Snapshot{}, ingestion.ErrVersionMoved
	}
	text, err := ExtractHTML(page.html(), c.cfg.MaxBytes)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	if page.Title != "" {
		text = page.Title + "\n" + text
	}
	return c.snapshot(ctx, ref, text, map[string]string{"title": page.Title, "etag": page.ETag}, "", "")
}

func (c *Connector) snapshot(ctx context.Context, ref ingestion.ImmutableSourceRef, text string, meta map[string]string, drive, item string) (ingestion.Snapshot, error) {
	clean, original, digest, err := ingestion.Sanitize([]byte(text), c.cfg.MaxBytes)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	// A site page has no item permission list on the Graph v1.0 sitePage
	// resource this connector reads, so its ACL cannot be mapped. It is
	// stored as acl:unknown, which no caller can present, so a page is always
	// hidden. It is never treated as visible to the whole workspace.
	perm := ingestion.PermissionState{Status: ingestion.PermissionGranted, Proof: ingestion.ProofProvider, CheckedAt: c.now(), Code: "ok", AuthzTags: []string{akfsource.TagACLUnknown}}
	if drive != "" {
		tags, err := c.itemTags(ctx, drive, item)
		if err != nil {
			return ingestion.Snapshot{}, err
		}
		perm.AuthzTags = tags
	}
	return ingestion.Snapshot{
		SourceID: c.cfg.SourceID, Location: ref.Location, Version: ref.Version,
		Content: clean, Digest: digest, OriginalDigest: original, Metadata: meta,
		Classification: "secondary", Permission: perm, FetchedAt: c.now(),
	}, nil
}

// Metadata returns non-content fields.
func (c *Connector) Metadata(ctx context.Context, ref ingestion.SourceRef) (ingestion.Metadata, error) {
	if err := c.checkLocation(ctx, ref.Location); err != nil {
		return ingestion.Metadata{}, err
	}
	if strings.Contains(ref.Location, "/pages/") {
		return ingestion.Metadata{Location: ref.Location, Kind: "page"}, nil
	}
	return ingestion.Metadata{Location: ref.Location, Kind: "file"}, nil
}

// Permissions reads Graph permissions for a drive item. A site page has no
// item ACL in this connector and is tagged acl:unknown, the same as its
// snapshot. Unknown is not an allow.
func (c *Connector) Permissions(ctx context.Context, ref ingestion.SourceRef) (ingestion.PermissionState, error) {
	state := ingestion.PermissionState{CheckedAt: c.now(), AuthzTags: []string{}}
	if ref.Location != "" {
		if err := c.checkLocation(ctx, ref.Location); err != nil {
			return ingestion.PermissionState{}, err
		}
	}
	if err := c.authorize(ctx); err != nil {
		return state, err
	}
	// A configured site id needs no lookup to list content, but a grant must
	// rest on a Graph answer about the site, never on token issuance alone.
	if err := c.probeSite(ctx); err != nil {
		return classifyPermission(state, err)
	}
	state.Status, state.Proof, state.Code = ingestion.PermissionGranted, ingestion.ProofProvider, "ok"
	if drive, item, err := parseItem(ref.Location); err == nil {
		tags, err := c.itemTags(ctx, drive, item)
		if err != nil {
			return classifyPermission(state, err)
		}
		state.AuthzTags = tags
	} else if strings.Contains(ref.Location, "/pages/") {
		state.AuthzTags = []string{akfsource.TagACLUnknown}
	}
	return state, nil
}

// classifyPermission is ingestion.ClassifyPermission for a failed site or
// item probe: a rate limit, a spent budget, a cancellation or a refused
// credential is returned as an error, never recorded as a permission state.
// No Graph answer is read as a confirmed denial. A 404 on the site or item
// can be a moved site or a deleted item as well as a withdrawn grant, and
// two denials in a row purge the source, so it stays unknown, which still
// denies.
func classifyPermission(state ingestion.PermissionState, err error) (ingestion.PermissionState, error) {
	state.AuthzTags = []string{}
	return ingestion.ClassifyPermission(state, err, false)
}

// maxPermissionPages bounds the @odata.nextLink pages read for one item's
// permissions. An item with more pages is a source failure, not a truncated
// (and so possibly narrower or wider) tag set.
const maxPermissionPages = 20

func (c *Connector) itemTags(ctx context.Context, drive, item string) ([]string, error) {
	var perms []permission
	err := c.eachPage(ctx, c.cfg.BaseURL+"/drives/"+url.PathEscape(drive)+"/items/"+url.PathEscape(item)+"/permissions", maxPermissionPages, func(body []byte) (string, error) {
		var page struct {
			Value []permission `json:"value"`
			Next  string       `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return "", fmt.Errorf("%w: permissions", ingestion.ErrUnavailable)
		}
		perms = append(perms, page.Value...)
		return page.Next, nil
	})
	if err != nil {
		return nil, err
	}
	return permissionTags(c.resolvedSite(), perms), nil
}

// eachPage reads link and follows @odata.nextLink through fn for at most
// maxPages pages. Every next link must stay on the Graph host. More pages
// than maxPages is ErrUnavailable, so a caller never acts on a partial list.
func (c *Connector) eachPage(ctx context.Context, link string, maxPages int, fn func(body []byte) (string, error)) error {
	for range maxPages {
		body, status, err := c.get(ctx, link)
		if err != nil || status != http.StatusOK {
			return graphErr(status, err)
		}
		next, err := fn(body)
		if err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		if err := c.allowLink(next); err != nil {
			return err
		}
		link = next
	}
	return fmt.Errorf("%w: graph page limit", ingestion.ErrUnavailable)
}

var _ akfsource.Connector = (*Connector)(nil)

// objectErr is graphErr for a request about one object. A response over the
// byte cap is a property of that object's version, so it is a per-object
// content rejection that lets the page commit. A listing keeps graphErr, so
// an oversized listing page stops the source and the checkpoint stays put.
func objectErr(status int, err error) error {
	if errors.Is(err, safehttp.ErrTooLarge) {
		return fmt.Errorf("%w: larger than the byte limit", ingestion.ErrContentRejected)
	}
	return graphErr(status, err)
}

// graphErr maps a Graph response or transport failure to the shared
// sentinels. Context errors pass through, so a cancelled sync reads as
// cancelled, not as an outage. Another transport failure is ErrUnavailable
// wrapping its cause; safehttp errors carry no URL or token. An oversized
// response is deliberately not wrapped: here it is a listing over the cap, a
// source failure, and safehttp.ErrTooLarge would make the sync reject one
// object instead (objectErr handles the per-object case).
func graphErr(status int, err error) error {
	var limited *safehttp.RateLimitError
	switch {
	case errors.Is(err, ingestion.ErrRateLimited) || errors.As(err, &limited):
		return ingestion.ErrRateLimited
	case errors.Is(err, ingestion.ErrBudgetExhausted) || errors.Is(err, ingestion.ErrNotAllowlisted),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, safehttp.ErrTooLarge):
		return fmt.Errorf("%w: graph response size", ingestion.ErrUnavailable)
	case err != nil:
		return fmt.Errorf("%w: graph: %w", ingestion.ErrUnavailable, err)
	case status == http.StatusNotFound:
		return ingestion.ErrNotFound
	}
	return ingestion.MapStatus("graph", status)
}
