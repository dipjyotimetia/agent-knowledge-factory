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
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

var (
	channelPattern = regexp.MustCompile(`^[A-Za-z0-9]{2,32}$`)
	tsPattern      = regexp.MustCompile(`^[0-9]{1,12}\.[0-9]{1,8}$`)
)

// ConnectorConfig configures a Slack SourceConnector for one allowlisted
// channel. Pinned mode names explicit message timestamps in Messages. Tracked
// mode reads the channel history through a cursor with an overlap window, and
// reads conversations.replies for each thread parent in that window.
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
	Text       string `json:"text"`
	TS         string `json:"ts"`
	ThreadTS   string `json:"thread_ts"`
	ReplyCount int    `json:"reply_count"`
	Subtype    string `json:"subtype"`
	Edited     struct {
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

// threadParent reports a channel message that owns replies. A reply that
// also appears in history (a thread broadcast) points thread_ts at its parent
// and is not expanded again.
func (m message) threadParent() bool {
	return m.ReplyCount > 0 && (m.ThreadTS == "" || m.ThreadTS == m.TS)
}

type envelope struct {
	OK       bool      `json:"ok"`
	Error    string    `json:"error"`
	Messages []message `json:"messages"`
	HasMore  bool      `json:"has_more"`
	Channel  struct {
		IsShared           bool `json:"is_shared"`
		IsExtShared        bool `json:"is_ext_shared"`
		IsPendingExtShared bool `json:"is_pending_ext_shared"`
	} `json:"channel"`
	Meta struct {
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
		case "invalid_auth", "not_authed", "token_revoked", "account_inactive", "token_expired", "missing_scope", "no_permission":
			return envelope{}, ingestion.ErrUnauthorized
		case "channel_not_found", "not_in_channel", "is_archived":
			// The whole channel is out of reach. That is not one message
			// vanishing: as ErrNotFound a fetch would be skipped and the
			// cursor would move past it, outside the overlap window for good.
			return envelope{}, errChannelGone
		case "thread_not_found", "message_not_found":
			// One message or thread is gone. That is deterministic for
			// this object; as a generic error it would abort every page
			// that includes it.
			return envelope{}, ingestion.ErrNotFound
		}
		return envelope{}, fmt.Errorf("%w: provider error", ingestion.ErrUnavailable)
	}
	return env, nil
}

// errChannelGone means the channel cannot be read (not found, the app is not
// a member, or archived). It is ErrUnauthorized, so a sync stops without
// moving its checkpoint, and Permissions still reads it as a confirmed
// denial, as it did when it was ErrNotFound.
var errChannelGone = fmt.Errorf("%w: channel not readable", ingestion.ErrUnauthorized)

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
	if len(env.Messages) > 0 && env.Messages[0].TS == ts {
		return env.Messages[0], nil
	}
	// A thread reply is not in channel history. conversations.replies accepts
	// the reply timestamp as well as the parent timestamp.
	return c.readReply(ctx, ts)
}

// readReply pages conversations.replies until it finds ts. The first message
// of a thread is the parent, so a reply may sit on a later page.
func (c *Connector) readReply(ctx context.Context, ts string) (message, error) {
	cursor := ""
	seen := map[string]struct{}{}
	for pages := 0; pages < 50; pages++ {
		q := url.Values{"channel": {c.cfg.Channel}, "ts": {ts}, "limit": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		env, err := c.call(ctx, "conversations.replies", q)
		if err != nil {
			return message{}, err
		}
		for _, m := range env.Messages {
			if m.TS == ts {
				return m, nil
			}
		}
		if !env.HasMore || env.Meta.Next == "" {
			return message{}, ingestion.ErrNotFound
		}
		if _, ok := seen[env.Meta.Next]; ok {
			return message{}, fmt.Errorf("%w: reply pagination", ingestion.ErrUnavailable)
		}
		seen[env.Meta.Next] = struct{}{}
		cursor = env.Meta.Next
	}
	return message{}, fmt.Errorf("%w: reply pagination", ingestion.ErrUnavailable)
}

// listReplies pages conversations.replies for a thread parent. oldest is the
// same overlap bound as the history scan, empty on a first or pinned read.
// The parent message itself is omitted; the caller already has it.
func (c *Connector) listReplies(ctx context.Context, threadTS, oldest string, limit int) ([]message, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	var out []message
	cursor := ""
	seen := map[string]struct{}{}
	for pages := 0; pages < 50; pages++ {
		q := url.Values{"channel": {c.cfg.Channel}, "ts": {threadTS}, "limit": {strconv.Itoa(limit)}}
		if oldest != "" {
			q.Set("oldest", oldest)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		env, err := c.call(ctx, "conversations.replies", q)
		if err != nil {
			return nil, err
		}
		for _, m := range env.Messages {
			if m.TS == threadTS || !tsPattern.MatchString(m.TS) {
				continue
			}
			out = append(out, m)
		}
		if !env.HasMore || env.Meta.Next == "" {
			return out, nil
		}
		if _, ok := seen[env.Meta.Next]; ok {
			return nil, fmt.Errorf("%w: reply pagination", ingestion.ErrUnavailable)
		}
		seen[env.Meta.Next] = struct{}{}
		cursor = env.Meta.Next
	}
	return nil, fmt.Errorf("%w: reply pagination", ingestion.ErrUnavailable)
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

// oldestQuery is the history overlap bound. Empty means the scan has no
// high-water mark yet and should read everything it is given.
func (c *Connector) oldestQuery(hw string) string {
	if hw == "" || hw == "0" {
		return ""
	}
	oldest := tsFloat(hw) - float64(c.cfg.OverlapSeconds)
	if oldest <= 0 {
		return ""
	}
	return strconv.FormatFloat(oldest, 'f', 6, 64)
}

func (c *Connector) messageChange(m message) (ingestion.Change, bool) {
	if !tsPattern.MatchString(m.TS) {
		return ingestion.Change{}, false
	}
	ch := ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(m.TS), Version: m.Version(),
		ObservedAt: c.now(), ContentID: m.Version()}
	switch {
	case m.deleted():
		ch.Kind, ch.Detail = ingestion.ChangeDelete, "deleted"
	case m.Subtype == "" || m.Subtype == "bot_message" || m.Subtype == "thread_broadcast" || m.Subtype == "me_message":
		ch.Kind = ingestion.ChangeUpsert
	default:
		return ingestion.Change{}, false
	}
	return ch, true
}

// Discover implements ingestion.SourceConnector. A scan reads channel history
// from the high-water mark minus the overlap window, page by page, and reads
// replies of each thread parent on that page with the same overlap bound.
// Re-reading the overlap is intended: the store deduplicates by (location,
// version). A message that is not returned is never inferred deleted.
func (c *Connector) Discover(ctx context.Context, _ ingestion.Scope, raw ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	if !c.cfg.Tracked {
		return c.discoverPinned(ctx, raw, limit)
	}
	cur, err := parseCursor(raw)
	if err != nil {
		return ingestion.ChangePage{}, err
	}
	q := url.Values{"channel": {c.cfg.Channel}, "limit": {strconv.Itoa(limit)}}
	oldest := c.oldestQuery(cur.hw)
	if oldest != "" {
		q.Set("oldest", oldest)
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
	seen := map[string]struct{}{}
	add := func(m message) {
		if tsPattern.MatchString(m.TS) {
			maxSeen = laterTS(maxSeen, m.TS)
		}
		ch, ok := c.messageChange(m)
		if !ok {
			return
		}
		if _, dup := seen[ch.Location]; dup {
			return
		}
		seen[ch.Location] = struct{}{}
		out.Changes = append(out.Changes, ch)
	}
	for _, m := range env.Messages {
		if !tsPattern.MatchString(m.TS) {
			continue
		}
		add(m)
		if !m.threadParent() {
			continue
		}
		replies, err := c.listReplies(ctx, m.TS, oldest, limit)
		if errors.Is(err, ingestion.ErrNotFound) {
			// The thread went away after history listed its parent.
			replies, err = nil, nil
		}
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		for _, r := range replies {
			add(r)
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

func (c *Connector) discoverPinned(ctx context.Context, raw ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	if raw == "done" {
		return ingestion.ChangePage{Next: "done"}, nil
	}
	out := ingestion.ChangePage{Next: "done"}
	seen := map[string]struct{}{}
	add := func(m message) {
		ch, ok := c.messageChange(m)
		if !ok {
			return
		}
		if _, dup := seen[ch.Location]; dup {
			return
		}
		seen[ch.Location] = struct{}{}
		out.Changes = append(out.Changes, ch)
	}
	for _, ts := range c.cfg.Messages {
		m, err := c.readMessage(ctx, ts)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		if _, ok := c.messageChange(m); ok {
			add(m)
		} else if tsPattern.MatchString(m.TS) {
			// The operator named this timestamp. Record it even when its
			// subtype is outside the history filter.
			ch := ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(m.TS), Version: m.Version(),
				Kind: ingestion.ChangeUpsert, ObservedAt: c.now(), ContentID: m.Version()}
			if _, dup := seen[ch.Location]; !dup {
				seen[ch.Location] = struct{}{}
				out.Changes = append(out.Changes, ch)
			}
		}
		if !m.threadParent() {
			continue
		}
		replies, err := c.listReplies(ctx, m.TS, "", limit)
		if errors.Is(err, ingestion.ErrNotFound) {
			// The thread went away after history listed its parent.
			replies, err = nil, nil
		}
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		for _, r := range replies {
			add(r)
		}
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
	meta := map[string]string{"channel": c.cfg.Channel}
	if m.ThreadTS != "" && m.ThreadTS != m.TS {
		meta["parent"] = m.ThreadTS
	}
	return ingestion.Snapshot{
		SourceID: c.cfg.SourceID, Location: ref.Location, Version: m.Version(), Content: clean, Digest: digest, OriginalDigest: original,
		Metadata: meta, Classification: c.cfg.Classification,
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
// Shareability needs the operator's expiring attestation, which also covers a
// private channel. A channel shared with another workspace or organisation is
// never served: the attestation is about this workspace's readers.
func (c *Connector) Permissions(ctx context.Context, _ ingestion.SourceRef) (ingestion.PermissionState, error) {
	state := ingestion.PermissionState{CheckedAt: c.now()}
	env, err := c.call(ctx, "conversations.info", url.Values{"channel": {c.cfg.Channel}})
	switch {
	case err == nil && (env.Channel.IsExtShared || env.Channel.IsPendingExtShared || env.Channel.IsShared):
		state.Status, state.Proof, state.Code = ingestion.PermissionDenied, ingestion.ProofProvider, "externally-shared"
	case err == nil:
		state.Status, state.Proof, state.Code = ingestion.PermissionGranted, ingestion.ProofNone, "reachable"
	case errors.Is(err, ingestion.ErrRateLimited), errors.Is(err, ingestion.ErrBudgetExhausted),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// Transient: never a denial, whatever else the error wraps.
		return state, err
	case errors.Is(err, ingestion.ErrNotFound), errors.Is(err, errChannelGone):
		state.Status, state.Proof, state.Code = ingestion.PermissionDenied, ingestion.ProofProvider, "not-found"
	case errors.Is(err, ingestion.ErrUnauthorized):
		return state, err
	default:
		state.Status, state.Proof, state.Code = ingestion.PermissionUnknown, ingestion.ProofNone, "unreachable"
	}
	return state, nil
}

var _ ingestion.SourceConnector = (*Connector)(nil)
var _ akfsource.Connector = (*Connector)(nil)
