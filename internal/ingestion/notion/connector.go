package notion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

var pageIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

// ConnectorConfig configures a Notion SourceConnector. Roots are the only
// pages it will read, plus their direct child pages in tracked mode. A page
// body is rendered from that page's block children. There is no workspace
// search.
type ConnectorConfig struct {
	SourceID       string
	BaseURL        string
	Token          string `json:"-"`
	Hosts          []string
	Roots          []string
	Tracked        bool
	Classification string
	MaxBytes       int
	Budget         ingestion.Budget
	AllowLoopback  bool
	Sleep          func(context.Context, time.Duration) error
	Now            func() time.Time
}

// String implements fmt.Stringer without the token.
func (c ConnectorConfig) String() string {
	return ingestion.Redacted("notion.ConnectorConfig", c.SourceID, c.Token)
}

// GoString implements fmt.GoStringer without the token.
func (c ConnectorConfig) GoString() string { return c.String() }

// Connector implements ingestion.SourceConnector. It is read-only.
type Connector struct {
	cfg    ConnectorConfig
	client *safehttp.Client
	base   *url.URL
}

// NewConnector builds a connector. It performs no network call.
func NewConnector(cfg ConnectorConfig) (*Connector, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("%w: base url", ingestion.ErrNotAllowlisted)
	}
	if len(cfg.Roots) == 0 {
		return nil, fmt.Errorf("%w: no roots", ingestion.ErrNotAllowlisted)
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 1 << 20
	}
	if cfg.Classification == "" {
		cfg.Classification = "secondary"
	}
	client := safehttp.New(safehttp.Policy{Hosts: cfg.Hosts, AllowLoopback: cfg.AllowLoopback, MaxBytes: int64(cfg.MaxBytes) * 2,
		MaxRetries: 2, Budget: cfg.Budget, Sleep: cfg.Sleep})
	if _, err := client.Vet(base); err != nil {
		return nil, fmt.Errorf("%w: base host", ingestion.ErrNotAllowlisted)
	}
	return &Connector{cfg: cfg, client: client, base: base}, nil
}

func (c *Connector) now() time.Time { return ingestion.UTCNow(c.cfg.Now) }

type page struct {
	ID       string `json:"id"`
	Edited   string `json:"last_edited_time"`
	Archived bool   `json:"archived"`
	InTrash  bool   `json:"in_trash"`
	Parent   struct {
		PageID string `json:"page_id"`
	} `json:"parent"`
	// title is the page title, taken from a title property. It is not the body.
	title string
}

func (c *Connector) get(ctx context.Context, path string, q url.Values) (*safehttp.Response, error) {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	if q != nil {
		u.RawQuery = q.Encode()
	}
	resp, err := c.client.Do(ctx, safehttp.Request{URL: &u, Bearer: c.cfg.Token, Header: http.Header{"Notion-Version": {"2022-06-28"}, "Accept": {"application/json"}}})
	if err != nil {
		return nil, ingestion.MapTransportErr(err)
	}
	switch {
	case resp.Status == http.StatusOK:
		return resp, nil
	case resp.Status == http.StatusNotFound:
		return nil, ingestion.ErrNotFound
	case resp.Status == http.StatusForbidden && resp.Header.Get("Retry-After") != "":
		// A 403 that asks the client to wait is a limit, never a denial.
		return nil, ingestion.ErrRateLimited
	case resp.Status == http.StatusForbidden:
		// restricted_resource: the integration lacks a capability. That is
		// a refusal, not a vanished page: as ErrNotFound a sync would skip
		// the page and move the cursor past it.
		return nil, errForbidden
	}
	return nil, ingestion.MapStatus("notion", resp.Status)
}

// errForbidden is a 403. It is ErrUnauthorized, so a sync stops without
// moving its checkpoint, and Permissions still reads it as a confirmed
// denial, as it did when 403 was mapped to ErrNotFound.
var errForbidden = fmt.Errorf("%w: forbidden", ingestion.ErrUnauthorized)

func (c *Connector) isRoot(id string) bool { return slices.Contains(c.cfg.Roots, id) }

func (c *Connector) location(id string) string { return "notion://" + id }

func (c *Connector) change(id, version string, kind ingestion.ChangeKind, detail string) ingestion.Change {
	return ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(id), Version: version, Kind: kind, ObservedAt: c.now(), Detail: detail, ContentID: version}
}

func (c *Connector) pageChange(ctx context.Context, p page, id string) (ingestion.Change, error) {
	if p.Archived || p.InTrash {
		return c.change(id, p.Edited, ingestion.ChangeDelete, "archived"), nil
	}
	version, err := c.upsertVersion(ctx, id, p.Edited)
	if err != nil {
		return ingestion.Change{}, err
	}
	return c.change(id, version, ingestion.ChangeUpsert, ""), nil
}

// hotWindow is how recent an edit must be for its minute-resolution
// last_edited_time to still be able to hide a second edit.
const hotWindow = 2 * time.Minute

// upsertVersion is last_edited_time, extended with a short body digest while
// the page is hot. Notion reports edits at minute resolution, so two edits in
// one minute share a time. A digest suffix keeps them apart. Older pages keep
// the plain time because no further edit can land in their minute.
func (c *Connector) upsertVersion(ctx context.Context, id, edited string) (string, error) {
	when, err := time.Parse(time.RFC3339, edited)
	if err != nil || c.now().Sub(when) >= hotWindow {
		return edited, nil
	}
	body, err := c.pageBody(ctx, id)
	if err != nil {
		if errors.Is(err, ingestion.ErrNotFound) || errors.Is(err, ingestion.ErrContentRejected) {
			return edited, nil
		}
		return "", err
	}
	_, _, digest, err := ingestion.Sanitize([]byte(body), c.cfg.MaxBytes)
	if err != nil {
		return edited, nil
	}
	return edited + "#" + strings.TrimPrefix(digest, "sha256:")[:12], nil
}

// Discover implements ingestion.SourceConnector. Cursor forms: "" starts a
// scan, "r:<root index>:<child cursor>" continues the children of a root, and
// "done" is a completed pinned scan.
func (c *Connector) Discover(ctx context.Context, _ ingestion.Scope, cursor ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	if !c.cfg.Tracked {
		return c.discoverPinned(ctx, cursor)
	}
	idx, child := 0, ""
	if cursor != "" {
		rest, ok := strings.CutPrefix(string(cursor), "r")
		num, tail, found := strings.Cut(rest, ":")
		n, err := strconv.Atoi(num)
		if !ok || !found || err != nil || n < 0 || n >= len(c.cfg.Roots) {
			return ingestion.ChangePage{}, fmt.Errorf("%w: cursor", ingestion.ErrNotAllowlisted)
		}
		idx, child = n, tail
	}
	root := c.cfg.Roots[idx]
	out := ingestion.ChangePage{Full: true}
	if child == "" {
		p, _, err := c.getPage(ctx, root)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		ch, err := c.pageChange(ctx, p, root)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		out.Changes = append(out.Changes, ch)
	}
	q := url.Values{"page_size": {strconv.Itoa(limit)}}
	if child != "" {
		q.Set("start_cursor", child)
	}
	resp, err := c.get(ctx, "/v1/blocks/"+url.PathEscape(root)+"/children", q)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	var kids struct {
		Results []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Edited   string `json:"last_edited_time"`
			Archived bool   `json:"archived"`
			InTrash  bool   `json:"in_trash"`
		} `json:"results"`
		HasMore bool      `json:"has_more"`
		Next    apiString `json:"next_cursor"`
	}
	if err := json.Unmarshal(resp.Body, &kids); err != nil {
		return ingestion.ChangePage{}, fmt.Errorf("%w: children", ingestion.ErrUnavailable)
	}
	for _, k := range kids.Results {
		if k.Type != "child_page" || !pageIDPattern.MatchString(k.ID) {
			continue
		}
		kind, detail, version := ingestion.ChangeUpsert, "", k.Edited
		if k.Archived || k.InTrash {
			kind, detail = ingestion.ChangeDelete, "archived"
		} else {
			var err error
			if version, err = c.upsertVersion(ctx, k.ID, k.Edited); err != nil {
				return ingestion.ChangePage{}, err
			}
		}
		out.Changes = append(out.Changes, c.change(k.ID, version, kind, detail))
	}
	switch {
	case kids.HasMore && kids.Next != "":
		out.More, out.Next = true, ingestion.Cursor("r"+strconv.Itoa(idx)+":"+string(kids.Next))
	case idx+1 < len(c.cfg.Roots):
		out.More, out.Next = true, ingestion.Cursor("r"+strconv.Itoa(idx+1)+":")
	default:
		// The scan read every root and every page of each root's children,
		// which is the whole tracked scope. A page absent from it was moved
		// out of a root, deleted or made unreadable, so absence is a deletion.
		// The sync still refuses to infer deletions from an empty listing.
		out.ListsAll = true
	}
	return out, nil
}

// pinnedGoneVersion is the version of the delete recorded for a configured
// page the provider no longer returns. It is stable, so a repeat is the same
// change.
const pinnedGoneVersion = "not-found"

func (c *Connector) discoverPinned(ctx context.Context, cursor ingestion.Cursor) (ingestion.ChangePage, error) {
	if cursor == "done" {
		return ingestion.ChangePage{Next: "done"}, nil
	}
	out := ingestion.ChangePage{Next: "done"}
	for _, id := range c.cfg.Roots {
		p, _, err := c.getPage(ctx, id)
		if errors.Is(err, ingestion.ErrNotFound) {
			// One configured page is gone or no longer shared. That is a
			// deletion of that page, not a failure of the page set: as an
			// error it would fail every later sync and never withdraw it.
			out.Changes = append(out.Changes, c.change(id, pinnedGoneVersion, ingestion.ChangeDelete, "not-found"))
			continue
		}
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		ch, err := c.pageChange(ctx, p, id)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		out.Changes = append(out.Changes, ch)
	}
	return out, nil
}

func (c *Connector) idOf(location string) (string, error) {
	id, ok := strings.CutPrefix(location, "notion://")
	if !ok || !pageIDPattern.MatchString(id) {
		return "", ingestion.ErrNotAllowlisted
	}
	return id, nil
}

// getPage reads one page object and returns it with its raw body.
func (c *Connector) getPage(ctx context.Context, id string) (page, []byte, error) {
	resp, err := c.get(ctx, "/v1/pages/"+url.PathEscape(id), nil)
	if err != nil {
		return page{}, nil, err
	}
	var p page
	if err := json.Unmarshal(resp.Body, &p); err != nil {
		return page{}, nil, fmt.Errorf("%w: page", ingestion.ErrUnavailable)
	}
	return p, resp.Body, nil
}

func (c *Connector) readPage(ctx context.Context, id string) (page, error) {
	p, body, err := c.getPage(ctx, id)
	if err != nil {
		return page{}, err
	}
	if !c.isRoot(id) && (!c.cfg.Tracked || !c.isRoot(p.Parent.PageID)) {
		return page{}, ingestion.ErrNotAllowlisted
	}
	p.title = plainTitle(body)
	return p, nil
}

// plainTitle reads the page title. The property is often named "title" and
// sometimes another name whose type is title. The page object has no body.
func plainTitle(raw []byte) string {
	var env struct {
		Properties map[string]struct {
			Type  string `json:"type"`
			Title []struct {
				Plain string `json:"plain_text"`
			} `json:"title"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return ""
	}
	if p, ok := env.Properties["title"]; ok {
		if s := joinPlain(p.Title); s != "" {
			return s
		}
	}
	for _, p := range env.Properties {
		if p.Type != "title" {
			continue
		}
		if s := joinPlain(p.Title); s != "" {
			return s
		}
	}
	return ""
}

func joinPlain(items []struct {
	Plain string `json:"plain_text"`
}) string {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it.Plain)
	}
	return b.String()
}

// Fetch implements ingestion.SourceConnector. The body is rendered from the
// page's block children. Notion serves only the current version, so a
// requested version that is no longer current is ErrVersionMoved. The
// version is checked before the block walk, so a moved page spends no
// further requests.
func (c *Connector) Fetch(ctx context.Context, ref ingestion.ImmutableSourceRef) (ingestion.Snapshot, error) {
	id, err := c.idOf(ref.Location)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	p, err := c.readPage(ctx, id)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	if p.Archived || p.InTrash {
		return ingestion.Snapshot{}, ingestion.ErrNotFound
	}
	edited, wantDigest, _ := strings.Cut(ref.Version, "#")
	if p.Edited != edited {
		return ingestion.Snapshot{}, ingestion.ErrVersionMoved
	}
	body, err := c.pageBody(ctx, id)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	clean, original, digest, err := ingestion.Sanitize([]byte(body), c.cfg.MaxBytes)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	if wantDigest != "" && !strings.HasPrefix(strings.TrimPrefix(digest, "sha256:"), wantDigest) {
		// A second edit landed in the same minute as the one that was listed.
		return ingestion.Snapshot{}, ingestion.ErrVersionMoved
	}
	title := p.title
	if title == "" {
		title = id
	}
	return ingestion.Snapshot{
		SourceID: c.cfg.SourceID, Location: ref.Location, Version: ref.Version, Content: clean, Digest: digest, OriginalDigest: original,
		Metadata: map[string]string{"title": safeTitle(title)}, Classification: c.cfg.Classification,
		Permission: ingestion.PermissionState{Status: ingestion.PermissionGranted, Proof: ingestion.ProofNone, CheckedAt: c.now(), Code: "ok"},
		FetchedAt:  c.now(),
	}, nil
}

// Metadata implements ingestion.SourceConnector.
func (c *Connector) Metadata(ctx context.Context, ref ingestion.SourceRef) (ingestion.Metadata, error) {
	id, err := c.idOf(ref.Location)
	if err != nil {
		return ingestion.Metadata{}, err
	}
	p, err := c.readPage(ctx, id)
	if err != nil {
		return ingestion.Metadata{}, err
	}
	var size int64
	if !p.Archived && !p.InTrash {
		body, err := c.pageBody(ctx, id)
		if err != nil {
			return ingestion.Metadata{}, err
		}
		size = int64(len(body))
	}
	return ingestion.Metadata{Location: ref.Location, Version: p.Edited, Kind: "page", Size: size, Archived: p.Archived || p.InTrash}, nil
}

// Permissions implements ingestion.SourceConnector. Notion has no API that
// states who can read a page, so a successful read proves reachability only.
// Shareability still needs the operator's expiring attestation.
func (c *Connector) Permissions(ctx context.Context, ref ingestion.SourceRef) (ingestion.PermissionState, error) {
	state := ingestion.PermissionState{CheckedAt: c.now()}
	id, err := c.idOf(ref.Location)
	if err != nil {
		return state, err
	}
	if _, err = c.get(ctx, "/v1/pages/"+url.PathEscape(id), nil); err != nil {
		return ingestion.ClassifyPermission(state, err, errors.Is(err, ingestion.ErrNotFound) || errors.Is(err, errForbidden))
	}
	state.Status, state.Proof, state.Code = ingestion.PermissionGranted, ingestion.ProofNone, "reachable"
	return state, nil
}

func safeTitle(s string) string {
	if len(s) > 200 {
		n := 200
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

var _ ingestion.SourceConnector = (*Connector)(nil)
var _ akfsource.Connector = (*Connector)(nil)
