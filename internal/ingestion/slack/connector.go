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
	Token          string `json:"-"`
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

// String implements fmt.Stringer without the token.
func (c ConnectorConfig) String() string {
	return ingestion.Redacted("slack.ConnectorConfig", c.SourceID, c.Token)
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

func (c *Connector) now() time.Time { return ingestion.UTCNow(c.cfg.Now) }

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
		return envelope{}, ingestion.MapTransportErr(err)
	}
	if resp.Status != http.StatusOK {
		// The Web API reports a missing channel or message inside a 200
		// envelope, so an HTTP 404 is a wrong endpoint, not a vanished
		// object: MapStatus keeps it ErrUnavailable, never ErrNotFound.
		return envelope{}, ingestion.MapStatus("slack", resp.Status)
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
	var found message
	stopped, err := c.eachReplyPage(ctx, ts, "", 200, func(page []message) bool {
		for _, m := range page {
			if m.TS == ts {
				found = m
				return true
			}
		}
		return false
	})
	switch {
	case err != nil:
		return message{}, err
	case !stopped:
		return message{}, ingestion.ErrNotFound
	}
	return found, nil
}

// listReplies pages conversations.replies for a thread parent. oldest is the
// same overlap bound as the history scan, empty on a first or pinned read.
// The parent message itself is omitted; the caller already has it.
func (c *Connector) listReplies(ctx context.Context, threadTS, oldest string, limit int) ([]message, error) {
	var out []message
	_, err := c.eachReplyPage(ctx, threadTS, oldest, limit, func(page []message) bool {
		for _, m := range page {
			if m.TS == threadTS || !tsPattern.MatchString(m.TS) {
				continue
			}
			out = append(out, m)
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// threadReplies is listReplies for a parent a listing just returned. A thread
// that went away since is empty, not an error.
func (c *Connector) threadReplies(ctx context.Context, threadTS, oldest string, limit int) ([]message, error) {
	replies, err := c.listReplies(ctx, threadTS, oldest, limit)
	if errors.Is(err, ingestion.ErrNotFound) {
		return nil, nil
	}
	return replies, err
}

// maxReplyPages bounds the conversations.replies pages read for one thread.
const maxReplyPages = 50

// eachReplyPage calls fn with each page of conversations.replies for ts
// (oldest may be empty) until fn returns true, the thread ends, or
// maxReplyPages pages. It reports whether fn stopped it. A repeated page
// cursor or more than maxReplyPages pages is ErrUnavailable.
func (c *Connector) eachReplyPage(ctx context.Context, ts, oldest string, limit int, fn func([]message) bool) (bool, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	cursor := ""
	seen := map[string]struct{}{}
	for range maxReplyPages {
		q := url.Values{"channel": {c.cfg.Channel}, "ts": {ts}, "limit": {strconv.Itoa(limit)}}
		if oldest != "" {
			q.Set("oldest", oldest)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		env, err := c.call(ctx, "conversations.replies", q)
		if err != nil {
			return false, err
		}
		if fn(env.Messages) {
			return true, nil
		}
		if !env.HasMore || env.Meta.Next == "" {
			return false, nil
		}
		if _, ok := seen[env.Meta.Next]; ok {
			return false, fmt.Errorf("%w: reply pagination", ingestion.ErrUnavailable)
		}
		seen[env.Meta.Next] = struct{}{}
		cursor = env.Meta.Next
	}
	return false, fmt.Errorf("%w: reply pagination", ingestion.ErrUnavailable)
}

// changeSet collects the changes of one Discover page, once per location.
type changeSet struct {
	c       *Connector
	seen    map[string]struct{}
	changes []ingestion.Change
}

func (c *Connector) newChangeSet() *changeSet {
	return &changeSet{c: c, seen: map[string]struct{}{}}
}

// put adds ch unless its location is already in the set.
func (s *changeSet) put(ch ingestion.Change) {
	if _, dup := s.seen[ch.Location]; dup {
		return
	}
	s.seen[ch.Location] = struct{}{}
	s.changes = append(s.changes, ch)
}

// add adds the change of m, if m is a kind the scan records.
func (s *changeSet) add(m message) {
	if ch, ok := s.c.messageChange(m); ok {
		s.put(ch)
	}
}

// cursor is "<high water>;<page cursor>;<max seen>". The high-water mark moves
// only when a whole scan finishes. A page cursor and max-seen live only
// inside a scan.
type cursor struct {
	hw, page, maxTS string
}

func parseCursor(raw ingestion.Cursor) (cursor, error) {
	if raw == "" {
		return cursor{hw: "0"}, nil
	}
	parts := strings.Split(string(raw), ";")
	if len(parts) != 3 {
		return cursor{}, ingestion.ErrNotAllowlisted
	}
	cur := cursor{hw: parts[0], maxTS: parts[2]}
	page, err := url.QueryUnescape(parts[1])
	if err != nil {
		return cursor{}, ingestion.ErrNotAllowlisted
	}
	cur.page = page
	for _, ts := range []string{cur.hw, cur.maxTS} {
		if ts != "" && ts != "0" && !tsPattern.MatchString(ts) {
			return cursor{}, ingestion.ErrNotAllowlisted
		}
	}
	return cur, nil
}

func (c cursor) String() string { return c.hw + ";" + url.QueryEscape(c.page) + ";" + c.maxTS }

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
	// Full and ListsAll stay false: history is never a complete listing.
	out := ingestion.ChangePage{}
	maxSeen := cur.maxTS
	set := c.newChangeSet()
	add := func(m message) {
		if tsPattern.MatchString(m.TS) {
			maxSeen = laterTS(maxSeen, m.TS)
		}
		set.add(m)
	}
	for _, m := range env.Messages {
		if !tsPattern.MatchString(m.TS) {
			continue
		}
		add(m)
		if !m.threadParent() {
			continue
		}
		replies, err := c.threadReplies(ctx, m.TS, oldest, limit)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		for _, r := range replies {
			add(r)
		}
	}
	out.Changes = set.changes
	if env.HasMore && env.Meta.Next != "" {
		out.More = true
		out.Next = ingestion.Cursor(cursor{hw: cur.hw, page: env.Meta.Next, maxTS: maxSeen}.String())
		return out, nil
	}
	newHW := laterTS(cur.hw, maxSeen)
	out.Next = ingestion.Cursor(cursor{hw: newHW}.String())
	return out, nil
}

// pinnedGoneVersion is the version of the delete recorded for a configured
// message the provider no longer has. It is stable, so a repeat is the same
// change.
const pinnedGoneVersion = "not-found"

func (c *Connector) discoverPinned(ctx context.Context, raw ingestion.Cursor, limit int) (ingestion.ChangePage, error) {
	if raw == "done" {
		return ingestion.ChangePage{Next: "done"}, nil
	}
	set := c.newChangeSet()
	for _, ts := range c.cfg.Messages {
		m, err := c.readMessage(ctx, ts)
		if errors.Is(err, ingestion.ErrNotFound) && tsPattern.MatchString(ts) {
			// One configured message is gone. That is a deletion of that
			// object, not a failure of the page: as an error it would fail
			// every later sync and never withdraw the message.
			set.put(ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(ts), Version: pinnedGoneVersion,
				Kind: ingestion.ChangeDelete, ObservedAt: c.now(), Detail: "not-found", ContentID: pinnedGoneVersion})
			continue
		}
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		if _, ok := c.messageChange(m); ok {
			set.add(m)
		} else if tsPattern.MatchString(m.TS) {
			// The operator named this timestamp. Record it even when its
			// subtype is outside the history filter.
			set.put(ingestion.Change{SourceID: c.cfg.SourceID, Location: c.location(m.TS), Version: m.Version(),
				Kind: ingestion.ChangeUpsert, ObservedAt: c.now(), ContentID: m.Version()})
		}
		if !m.threadParent() {
			continue
		}
		replies, err := c.threadReplies(ctx, m.TS, "", limit)
		if err != nil {
			return ingestion.ChangePage{}, err
		}
		for _, r := range replies {
			set.add(r)
		}
	}
	return ingestion.ChangePage{Changes: set.changes, Next: "done"}, nil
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
	case err != nil:
		return ingestion.ClassifyPermission(state, err, errors.Is(err, ingestion.ErrNotFound) || errors.Is(err, errChannelGone))
	case env.Channel.IsExtShared || env.Channel.IsPendingExtShared || env.Channel.IsShared:
		state.Status, state.Proof, state.Code = ingestion.PermissionDenied, ingestion.ProofProvider, "externally-shared"
	default:
		state.Status, state.Proof, state.Code = ingestion.PermissionGranted, ingestion.ProofNone, "reachable"
	}
	return state, nil
}

var _ ingestion.SourceConnector = (*Connector)(nil)
var _ akfsource.Connector = (*Connector)(nil)
