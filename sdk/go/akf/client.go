package akf

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TokenProvider returns the bearer token for the next request. It is called
// for every HTTP request, so it can refresh an expiring token. The client
// never stores the value.
type TokenProvider func(ctx context.Context) (string, error)

// StaticToken is a TokenProvider for a fixed token, for local development.
func StaticToken(token string) TokenProvider {
	return func(context.Context) (string, error) { return token, nil }
}

// Kind selects a built-in transport.
type Kind string

// Transports.
const (
	// KindMCP is the remote MCP endpoint at BaseURL + /mcp. It is the default.
	KindMCP Kind = "mcp"
	// KindREST is the control API under BaseURL + /v1.
	KindREST Kind = "rest"
)

// Op names an operation. The values are the MCP tool names.
type Op string

// Operations.
const (
	OpSearch         Op = "knowledge.search"
	OpGet            Op = "knowledge.get"
	OpContext        Op = "knowledge.context"
	OpReportGap      Op = "knowledge.report_gap"
	OpSubmitFeedback Op = "knowledge.submit_feedback"
	OpGapStatus      Op = "knowledge.get_gap_status"
	OpSubmitEvents   Op = "experience.submit_events"
	OpList           Op = "knowledge.list"
	OpListGaps       Op = "knowledge.list_gaps"
)

// Backend carries one operation to the service and decodes its answer into
// out. A failure must be an *Error so the client can decide whether to retry.
// The built-in transports implement it, and a test or mock can too. There is
// no way to name an operation outside the list above.
type Backend interface {
	Call(ctx context.Context, op Op, in, out any) error
	Close() error
}

// Options configures a Client.
type Options struct {
	// BaseURL is the service origin, for example https://akf.example.com.
	BaseURL string
	// Token supplies the bearer token. Required unless Backend is set.
	Token TokenProvider
	// HTTPClient supplies the TLS configuration, proxy and connection pool. The
	// client copies it: it never mutates yours, ignores its redirect policy
	// (it follows none) and uses its Transport.
	HTTPClient *http.Client
	// Timeout bounds one attempt. Default 30s.
	Timeout time.Duration
	// Kind selects the transport. Default KindMCP.
	Kind Kind
	// Backend replaces the built-in transport. BaseURL and Token are then unused.
	Backend Backend
	// MaxRetries is the number of retries after the first attempt, for an
	// idempotent request only. Zero means 2. Negative means none.
	MaxRetries int
	// Backoff returns the wait before retry n (1-based). retryAfter is the
	// server's hint, or zero. The default is 200ms doubling to 5s, never less
	// than retryAfter and never more than 30s.
	Backoff func(attempt int, retryAfter time.Duration) time.Duration
	// Sleep waits for d or until ctx ends. The default uses a timer. Tests
	// replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	// Clock is the time source for event timestamps.
	Clock func() time.Time
	// UserAgent defaults to akf-go-sdk.
	UserAgent string
}

// Client calls the agent surface. It is safe for concurrent use.
type Client struct {
	backend    Backend
	maxRetries int
	backoff    func(int, time.Duration) time.Duration
	sleep      func(context.Context, time.Duration) error
	clock      func() time.Time
	timeout    time.Duration
}

const (
	defaultTimeout = 30 * time.Second
	maxRetryWait   = 30 * time.Second
)

// New builds a client. It does not contact the service.
func New(opts Options) (*Client, error) {
	c := &Client{maxRetries: opts.MaxRetries, backoff: opts.Backoff, sleep: opts.Sleep, clock: opts.Clock, timeout: opts.Timeout}
	switch {
	case c.maxRetries == 0:
		c.maxRetries = 2
	case c.maxRetries < 0:
		c.maxRetries = 0
	}
	if c.backoff == nil {
		c.backoff = defaultBackoff
	}
	if c.sleep == nil {
		c.sleep = sleepContext
	}
	if c.clock == nil {
		c.clock = time.Now
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if opts.Backend != nil {
		c.backend = opts.Backend
		return c, nil
	}
	base, err := checkBaseURL(opts.BaseURL)
	if err != nil {
		return nil, err
	}
	if opts.Token == nil {
		return nil, errors.New("akf: a token provider is required")
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = "akf-go-sdk"
	}
	hc := newHTTPClient(opts.HTTPClient, base, opts.Token, ua)
	switch opts.Kind {
	case "", KindMCP:
		c.backend = &mcpBackend{base: base, http: hc}
	case KindREST:
		c.backend = &restBackend{base: base, http: hc}
	default:
		return nil, errors.New("akf: unknown transport kind")
	}
	return c, nil
}

// Close releases the client's idle connections and its MCP session. The
// transport of a caller-supplied HTTPClient is left alone. The client can be
// discarded without it.
func (c *Client) Close() error { return c.backend.Close() }

func checkBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("akf: base URL must be an origin such as https://akf.example.com")
	}
	if u.Scheme == "https" {
		return u, nil
	}
	if u.Scheme == "http" && isLoopback(u.Hostname()) {
		return u, nil
	}
	return nil, ErrInsecureURL
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func defaultBackoff(attempt int, retryAfter time.Duration) time.Duration {
	d := max(retryAfter, min(200*time.Millisecond<<(attempt-1), 5*time.Second))
	return min(d, maxRetryWait)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// call runs one operation, retrying only when idempotent says repeating it is
// safe and the failure is transient.
func (c *Client) call(ctx context.Context, op Op, idempotent bool, in, out any) error {
	for attempt := 0; ; attempt++ {
		// Each attempt decodes into a fresh value, so a failed attempt's
		// partial result never leaks into out; out is set only on success.
		var raw json.RawMessage
		attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
		err := c.backend.Call(attemptCtx, op, in, &raw)
		cancel()
		if err == nil {
			if uerr := json.Unmarshal(raw, out); uerr != nil {
				return &Error{Op: string(op), Code: "invalid_response", Message: "the response could not be decoded", cause: uerr}
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) {
			apiErr = &Error{Op: string(op), Code: "network", Message: "the request did not complete", cause: err}
			err = apiErr
		}
		if !idempotent || !apiErr.Retryable() || attempt >= c.maxRetries {
			return err
		}
		if serr := c.sleep(ctx, c.backoff(attempt+1, apiErr.RetryAfter)); serr != nil {
			return serr
		}
	}
}

// Search finds approved knowledge in the credential's workspace.
func (c *Client) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, &Error{Op: string(OpSearch), Code: "invalid_request", Message: "query is required"}
	}
	var out SearchResponse
	if err := c.call(ctx, OpSearch, true, req, &out); err != nil {
		return nil, err
	}
	out.UntrustedContent, out.Notice = true, ContextNotice
	return &out, nil
}

// Get reads one approved item of the active release by URI.
func (c *Client) Get(ctx context.Context, uri string) (*Item, error) {
	if uri == "" {
		return nil, &Error{Op: string(OpGet), Code: "invalid_request", Message: "uri is required"}
	}
	var out Item
	if err := c.call(ctx, OpGet, true, map[string]string{"uri": uri}, &out); err != nil {
		return nil, err
	}
	out.UntrustedContent, out.Notice = true, ContextNotice
	return &out, nil
}

// Context assembles cited, budgeted text for a query at the active release.
// The text is untrusted reference data. Status no_answer or conflicting means
// there is no settled supported text.
func (c *Client) Context(ctx context.Context, req ContextRequest) (*ContextBundle, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, &Error{Op: string(OpContext), Code: "invalid_request", Message: "query is required"}
	}
	var out ContextBundle
	if err := c.call(ctx, OpContext, true, req, &out); err != nil {
		return nil, err
	}
	out.UntrustedContent, out.Notice = true, ContextNotice
	return &out, nil
}

// ReportGap reports a knowledge gap. The idempotency key is report.ClientEventID.
// When it is empty the client generates one before the first attempt, so a
// retry of this call (and only that) repeats the same key and returns the same
// gap. To make a repeat from your own code safe, set it yourself.
func (c *Client) ReportGap(ctx context.Context, report GapReport) (*Gap, error) {
	if report.ClientEventID == "" {
		id, err := randomID(OpReportGap)
		if err != nil {
			return nil, err
		}
		report.ClientEventID = "sdk-" + id
	}
	var out Gap
	if err := c.call(ctx, OpReportGap, true, report, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GapStatus reads the lifecycle state of a gap in the credential's workspace.
func (c *Client) GapStatus(ctx context.Context, id string) (*Gap, error) {
	if id == "" {
		return nil, &Error{Op: string(OpGapStatus), Code: "invalid_request", Message: "gap id is required"}
	}
	var out Gap
	if err := c.call(ctx, OpGapStatus, true, map[string]string{"gap_id": id}, &out); err != nil {
		return nil, err
	}
	out.UntrustedContent, out.Notice = true, GapNotice
	return &out, nil
}

// List pages the approved items of the active release in URI order, metadata
// only. Read an item's body with Get. Pass NextCursor back as req.Cursor.
func (c *Client) List(ctx context.Context, req ListRequest) (*ListResponse, error) {
	var out ListResponse
	if err := c.call(ctx, OpList, true, req, &out); err != nil {
		return nil, err
	}
	out.UntrustedContent, out.Notice = true, ContextNotice
	return &out, nil
}

// ListGaps pages gaps newest first. An agent credential lists only the gaps it
// reported. Pass NextCursor back as req.Cursor.
func (c *Client) ListGaps(ctx context.Context, req PageRequest) (*GapPage, error) {
	var out GapPage
	if err := c.call(ctx, OpListGaps, true, req, &out); err != nil {
		return nil, err
	}
	out.UntrustedContent, out.Notice = true, GapNotice
	for i := range out.Gaps {
		out.Gaps[i].UntrustedContent, out.Gaps[i].Notice = true, GapNotice
	}
	return &out, nil
}

// SubmitFeedback records an observation about a published release. It is
// retried only when fb.SourceEventID is set: without an idempotency key a replay
// would record a second observation.
func (c *Client) SubmitFeedback(ctx context.Context, fb Feedback) (*FeedbackAck, error) {
	var out FeedbackAck
	if err := c.call(ctx, OpSubmitFeedback, fb.SourceEventID != "", fb, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SubmitEvents sends a batch of at most MaxEventsPerBatch events about your own
// runs. Every event needs a ClientEventID, and resending an event with the same
// ID and content is safe, which is what makes a retry safe. Events the server
// rejects are returned in an *EventsRejectedError together with the result for
// the others.
func (c *Client) SubmitEvents(ctx context.Context, events []Event) (*EventsResult, error) {
	if len(events) == 0 || len(events) > MaxEventsPerBatch {
		return nil, &Error{Op: string(OpSubmitEvents), Code: "invalid_batch", Message: "a batch holds 1 to 100 events"}
	}
	for _, e := range events {
		if e.ClientEventID == "" {
			return nil, &Error{Op: string(OpSubmitEvents), Code: "invalid_batch", Message: "every event needs a client_event_id"}
		}
	}
	var out EventsResult
	if err := c.call(ctx, OpSubmitEvents, true, map[string]any{"events": events}, &out); err != nil {
		return nil, err
	}
	var rejected []EventReceipt
	for _, r := range out.Receipts {
		if r.Status == ReceiptRejected {
			rejected = append(rejected, r)
		}
	}
	if len(rejected) > 0 {
		return &out, &EventsRejectedError{Receipts: rejected}
	}
	return &out, nil
}

// randomID returns 24 random hex characters. A failing system random source
// is reported as an error of op rather than a panic in the caller's process.
func randomID(op Op) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", &Error{Op: string(op), Code: "internal", Message: "no system randomness for a generated id", cause: err}
	}
	return hex.EncodeToString(b[:]), nil
}
