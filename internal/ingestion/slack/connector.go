package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

var (
	channelPattern = regexp.MustCompile(`^[A-Za-z0-9]{2,32}$`)
	tsPattern      = regexp.MustCompile(`^[0-9]{1,12}\.[0-9]{1,8}$`)
)

// ConnectorConfig configures a Slack SourceConnector for one allowlisted
// channel. Pinned mode names explicit message timestamps in Messages. Tracked
// mode reads the channel history through a cursor with an overlap window.
type ConnectorConfig struct {
	SourceID       string
	BaseURL        string
	Token          string
	Hosts          []string
	Channel        string
	Messages       []string
	Tracked        bool
	Classification string
	OverlapSeconds int
	MaxBytes       int
	Budget         ingestion.Budget
	AllowLoopback  bool
	Sleep          func(context.Context, time.Duration) error
	Now            func() time.Time
}

// Connector implements ingestion.SourceConnector. It is read-only.
type Connector struct {
	cfg    ConnectorConfig
	client *safehttp.Client
	base   *url.URL
}

// NewConnector builds a connector. It performs no network call.
func NewConnector(cfg ConnectorConfig) (*Connector, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Host == "" || !channelPattern.MatchString(cfg.Channel) {
		return nil, fmt.Errorf("%w: base url or channel", ingestion.ErrNotAllowlisted)
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 1 << 20
	}
	if cfg.Classification == "" {
		cfg.Classification = "secondary"
	}
	if cfg.OverlapSeconds <= 0 {
		cfg.OverlapSeconds = 300
	}
	client := safehttp.New(safehttp.Policy{Hosts: cfg.Hosts, AllowLoopback: cfg.AllowLoopback, MaxBytes: int64(cfg.MaxBytes) * 2,
		MaxRetries: 2, Budget: cfg.Budget, Sleep: cfg.Sleep})
	if _, err := client.Vet(base); err != nil {
		return nil, fmt.Errorf("%w: base host", ingestion.ErrNotAllowlisted)
	}
	return &Connector{cfg: cfg, client: client, base: base}, nil
}

func (c *Connector) now() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

type message struct {
	Text    string `json:"text"`
	TS      string `json:"ts"`
	Subtype string `json:"subtype"`
	Edited  struct {
		TS string `json:"ts"`
	} `json:"edited"`
}

// Version is the edit timestamp when the message was edited, else its own.
func (m message) Version() string {
	if m.Edited.TS != "" {
		return m.Edited.TS
	}
	return m.TS
}

func (m message) deleted() bool { return m.Subtype == "tombstone" || m.Subtype == "message_deleted" }

type envelope struct {
	OK       bool      `json:"ok"`
	Error    string    `json:"error"`
	Messages []message `json:"messages"`
	HasMore  bool      `json:"has_more"`
	Meta     struct {
		Next string `json:"next_cursor"`
	} `json:"response_metadata"`
}

func (c *Connector) call(ctx context.Context, method string, q url.Values) (envelope, error) {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + "/api/" + method
	u.RawQuery = q.Encode()
	resp, err := c.client.Do(ctx, safehttp.Request{URL: &u, Bearer: c.cfg.Token, Header: http.Header{"Accept": {"application/json"}}})
	if err != nil {
		return envelope{}, mapErr(err)
	}
	switch {
	case resp.Status == http.StatusUnauthorized:
		return envelope{}, ingestion.ErrUnauthorized
	case resp.Status >= 500:
		return envelope{}, ingestion.ErrUnavailable
	case resp.Status != http.StatusOK:
		return envelope{}, fmt.Errorf("slack status %d", resp.Status)
	}
	var env envelope
	if err := json.Unmarshal(resp.Body, &env); err != nil {
		return envelope{}, fmt.Errorf("%w: response", ingestion.ErrUnavailable)
	}
	if !env.OK {
		switch env.Error {
		case "ratelimited":
			return envelope{}, ingestion.ErrRateLimited
		case "invalid_auth", "not_authed", "token_revoked", "account_inactive", "token_expired":
			return envelope{}, ingestion.ErrUnauthorized
		case "channel_not_found", "not_in_channel", "is_archived", "missing_scope":
			return envelope{}, ingestion.ErrNotFound
		}
		return envelope{}, fmt.Errorf("%w: provider error", ingestion.ErrUnavailable)
	}
	return env, nil
}

func mapErr(err error) error {
	var rl *safehttp.RateLimitError
	switch {
	case errors.As(err, &rl):
		return ingestion.ErrRateLimited
	case errors.Is(err, safehttp.ErrNotAllowed):
		return fmt.Errorf("%w: %w", ingestion.ErrNotAllowlisted, err)
	case errors.Is(err, safehttp.ErrTooLarge):
		return fmt.Errorf("%w: response size", ingestion.ErrContentRejected)
	case errors.Is(err, ingestion.ErrBudgetExhausted), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return fmt.Errorf("%w: %w", ingestion.ErrUnavailable, err)
}

func (c *Connector) location(ts string) string { return "slack://" + c.cfg.Channel + "/" + ts }

func (c *Connector) readMessage(ctx context.Context, ts string) (message, error) {
	if !tsPattern.MatchString(ts) {
		return message{}, ingestion.ErrNotAllowlisted
	}
	env, err := c.call(ctx, "conversations.history", url.Values{"channel": {c.cfg.Channel}, "latest": {ts}, "inclusive": {"true"}, "limit": {"1"}})
	if err != nil {
		return message{}, err
	}
	if len(env.Messages) == 0 || env.Messages[0].TS != ts {
		return message{}, ingestion.ErrNotFound
	}
	return env.Messages[0], nil
}

// cursor is "<high water>;<page cursor>;<max seen>". The high-water mark moves
// only when a whole scan finishes. A page cursor and max-seen live only
// inside a scan.
type cursor struct {
	hw, page, max string
}

func parseCursor(raw ingestion.Cursor) (cursor, error) {
	if raw == "" {
		return cursor{hw: "0"}, nil
	}
	parts := strings.Split(string(raw), ";")
	if len(parts) != 3 {
		return cursor{}, ingestion.ErrNotAllowlisted
	}
	cur := cursor{hw: parts[0], max: parts[2]}
	page, err := url.QueryUnescape(parts[1])
	if err != nil {
		return cursor{}, ingestion.ErrNotAllowlisted
	}
	cur.page = page
	for _, ts := range []string{cur.hw, cur.max} {
		if ts != "" && ts != "0" && !tsPattern.MatchString(ts) {
			return cursor{}, ingestion.ErrNotAllowlisted
		}
	}
	return cur, nil
}

func (c cursor) String() string { return c.hw + ";" + url.QueryEscape(c.page) + ";" + c.max }

func tsFloat(ts string) float64 {
	f, _ := strconv.ParseFloat(ts, 64)
	return f
}

func laterTS(a, b string) string {
	if tsFloat(b) > tsFloat(a) {
		return b
	}
	return a
}

// Discover implements ingestion.SourceConnector. A scan reads channel history
// from the high-water mark minus the overlap window, page by page. Re-reading
// the overlap is intended: the store deduplicates by (location, version). A
// message that is not returned is never inferred deleted.
func (c *Connector) Discover(ctx context.Context, _ ingestion.Scope, raw ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	if !c.cfg.Tracked {
		return c.discoverPinned(ctx, raw)
	}
	cur, err := parseCursor(raw)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	q := url.Values{"channel": {c.cfg.Channel}, "limit": {strconv.Itoa(limit)}}
	if cur.hw != "" && cur.hw != "0" {
		oldest := tsFloat(cur.hw) - float64(c.cfg.OverlapSeconds)
		if oldest > 0 {
			q.Set("oldest", strconv.FormatFloat(oldest, 'f', 6, 64))
		}
	}
	if cur.page != "" {
		q.Set("cursor", cur.page)
	}
	env, err := c.call(ctx, "conversations.history", q)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	out := ingestion.ChangePage{Full: false, ListsAll: false}
	maxSeen := cur.max
	for _, m := range env.Messages {
		if !tsPattern.MatchString(m.TS) {
			continue
		}
		maxSeen = laterTS(maxSeen, m.TS)
		switch {
		case m.deleted():
			out.Changes = append(out.Changes, ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(m.TS), Version: m.Version(),
				Kind: ingestion.ChangeDelete, ObservedAt: c.now(), Detail: "deleted", ContentID: m.Version()})
		case m.Subtype == "" || m.Subtype == "bot_message" || m.Subtype == "thread_broadcast" || m.Subtype == "me_message":
			out.Changes = append(out.Changes, ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(m.TS), Version: m.Version(),
				Kind: ingestion.ChangeUpsert, ObservedAt: c.now(), ContentID: m.Version()})
		}
	}
	if env.HasMore && env.Meta.Next != "" {
		out.More = true
		out.Next = ingestion.Cursor(cursor{hw: cur.hw, page: env.Meta.Next, max: maxSeen}.String())
		return out, nil
	}
	newHW := laterTS(cur.hw, maxSeen)
	out.Next = ingestion.Cursor(cursor{hw: newHW}.String())
	return out, nil
}

func (c *Connector) discoverPinned(ctx context.Context, raw ingestion.Cursor) (ingestion.ChangePage, error) {
	if raw == "done" {
		return ingestion.ChangePage{Next: "done"}, nil
	}
	out := ingestion.ChangePage{Next: "done"}
	for _, ts := range c.cfg.Messages {
		m, err := c.readMessage(ctx, ts)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		out.Changes = append(out.Changes, ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(ts), Version: m.Version(),
			Kind: ingestion.ChangeUpsert, ObservedAt: c.now(), ContentID: m.Version()})
	}
	return out, nil
}

func (c *Connector) tsOf(location string) (string, error) {
	rest, ok := strings.CutPrefix(location, "slack://"+c.cfg.Channel+"/")
	if !ok || !tsPattern.MatchString(rest) {
		return "", ingestion.ErrNotAllowlisted
	}
	return rest, nil
}

// Fetch implements ingestion.SourceConnector.
func (c *Connector) Fetch(ctx context.Context, ref ingestion.ImmutableSourceRef) (ingestion.Snapshot, error) {
	ts, err := c.tsOf(ref.Location)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	m, err := c.readMessage(ctx, ts)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	if m.deleted() {
		return ingestion.Snapshot{}, ingestion.ErrNotFound
	}
	if m.Version() != ref.Version {
		return ingestion.Snapshot{}, ingestion.ErrVersionMoved
	}
	clean, original, digest, err := ingestion.Sanitize([]byte(m.Text), c.cfg.MaxBytes)
	if err != nil {
		return ingestion.Snapshot{}, err
	}
	return ingestion.Snapshot{
		SourceID: c.cfg.SourceID, Location: ref.Location, Version: m.Version(), Content: clean, Digest: digest, OriginalDigest: original,
		Metadata: map[string]string{"channel": c.cfg.Channel}, Classification: c.cfg.Classification,
		Permission: ingestion.PermissionState{Status: ingestion.PermissionGranted, Proof: ingestion.ProofNone, CheckedAt: c.now(), Code: "ok"},
		FetchedAt:  c.now(),
	}, nil
}

// Metadata implements ingestion.SourceConnector.
func (c *Connector) Metadata(ctx context.Context, ref ingestion.SourceRef) (ingestion.Metadata, error) {
	ts, err := c.tsOf(ref.Location)
	if err != nil {
		return ingestion.Metadata{}, err
	}
	m, err := c.readMessage(ctx, ts)
	if err != nil {
		return ingestion.Metadata{}, err
	}
	return ingestion.Metadata{Location: ref.Location, Version: m.Version(), Kind: "message", Size: int64(len(m.Text)), Archived: m.deleted()}, nil
}

// Permissions implements ingestion.SourceConnector. conversations.info proves
// the credential can still read the channel and nothing about who else can.
// Shareability needs the operator's expiring attestation.
func (c *Connector) Permissions(ctx context.Context, _ ingestion.SourceRef) (ingestion.PermissionState, error) {
	state := ingestion.PermissionState{CheckedAt: c.now()}
	_, err := c.call(ctx, "conversations.info", url.Values{"channel": {c.cfg.Channel}})
	switch {
	case err == nil:
		state.Status, state.Proof, state.Code = ingestion.PermissionGranted, ingestion.ProofNone, "reachable"
	case errors.Is(err, ingestion.ErrNotFound):
		state.Status, state.Proof, state.Code = ingestion.PermissionDenied, ingestion.ProofProvider, "not-found"
	case errors.Is(err, ingestion.ErrRateLimited), errors.Is(err, ingestion.ErrUnauthorized), errors.Is(err, ingestion.ErrBudgetExhausted),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return state, err
	default:
		state.Status, state.Proof, state.Code = ingestion.PermissionUnknown, ingestion.ProofNone, "unreachable"
	}
	return state, nil
}

var _ ingestion.SourceConnector = (*Connector)(nil)
