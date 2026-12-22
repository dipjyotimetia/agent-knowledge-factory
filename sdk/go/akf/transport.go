package akf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxErrorBody bounds how much of an error response is read.
const maxErrorBody = 4 << 10

// maxResponseBody bounds a successful response.
const maxResponseBody = 8 << 20

type holderKey struct{}

// failureHolder carries the HTTP failure of one call from the round tripper
// to the transport that made the call, because the MCP client reports only the
// status text.
type failureHolder struct {
	mu  sync.Mutex
	err *Error
}

func (h *failureHolder) set(e *Error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err == nil {
		h.err = e
	}
}

func (h *failureHolder) get() *Error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// authTransport adds the credential. It sends it to one host only and fails
// rather than send it anywhere else, which is what keeps a redirect from
// carrying the token away.
type authTransport struct {
	base   http.RoundTripper
	host   string
	scheme string
	token  TokenProvider
	ua     string
	// owned is set when the client built base itself. Only then does
	// CloseIdleConnections reach it: a caller's transport, or one shared by
	// the process, is never closed by this client.
	owned bool
}

// CloseIdleConnections closes the idle connections of a transport this
// client owns. http.Client.CloseIdleConnections calls it.
func (t *authTransport) CloseIdleConnections() {
	if !t.owned {
		return
	}
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.host || req.URL.Scheme != t.scheme {
		return nil, errors.New("akf: refusing to send credentials to another host")
	}
	token, err := t.token(req.Context())
	if err != nil {
		return nil, fmt.Errorf("akf: token provider: %w", err)
	}
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return nil, ErrNoToken
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", t.ua)
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		if holder, ok := req.Context().Value(holderKey{}).(*failureHolder); ok {
			holder.set(readFailure(resp))
		}
	}
	return resp, nil
}

// readFailure reads a bounded error body, restores it and returns the failure.
func readFailure(resp *http.Response) *Error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return failureFrom(resp.StatusCode, resp.Header, raw)
}

func failureFrom(status int, header http.Header, body []byte) *Error {
	var parsed struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
		Field     string `json:"field"`
		Reason    string `json:"reason"`
		GapID     string `json:"gap_id"`

		Allowed []string `json:"allowed"`
	}
	_ = json.Unmarshal(body, &parsed)
	e := &Error{Status: status, Code: parsed.Code, Message: parsed.Message, RequestID: parsed.RequestID}
	if isField(parsed.Field) {
		e.Field = parsed.Field
	}
	if isCode(parsed.Reason) {
		e.Reason = parsed.Reason
	}
	e.setAllowed(parsed.Allowed)
	if isField(parsed.GapID) {
		e.GapID = parsed.GapID
	}
	if e.Code == "" {
		e.Code = codeFromStatus(status)
	}
	if e.RequestID == "" {
		// A non-JSON body (from a proxy, say) carries no request_id; the
		// header may.
		e.RequestID = header.Get("X-Request-ID")
	}
	if len(e.RequestID) > 128 {
		e.RequestID = e.RequestID[:128]
	}
	if len(e.Message) > 300 {
		e.Message = e.Message[:300]
	}
	if secs, err := strconv.Atoi(header.Get("Retry-After")); err == nil && secs >= 0 {
		e.RetryAfter = min(time.Duration(secs)*time.Second, maxRetryWait)
	}
	return e
}

// newHTTPClient wraps the caller's transport, or a private copy of
// http.DefaultTransport when the caller gave none, so Close releases this
// client's connections and never those of the caller or of the process.
func newHTTPClient(user *http.Client, target *url.URL, token TokenProvider, ua string) *http.Client {
	base, owned := http.RoundTripper(http.DefaultTransport), false
	if user != nil && user.Transport != nil {
		base = user.Transport
	} else if def, ok := http.DefaultTransport.(*http.Transport); ok {
		base, owned = def.Clone(), true
	}
	return &http.Client{
		Transport: &authTransport{base: base, host: target.Host, scheme: target.Scheme, token: token, ua: ua, owned: owned},
		// A redirect is a failure: the credential must not follow it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// restBackend is the control API under /v1.
type restBackend struct {
	base *url.URL
	http *http.Client
}

func (b *restBackend) Close() error { b.http.CloseIdleConnections(); return nil }

func (b *restBackend) Call(ctx context.Context, op Op, in, out any) error {
	var method, path string
	var query url.Values
	var body any
	switch op {
	case OpSearch:
		r, ok := in.(SearchRequest)
		if !ok {
			return badInput(op)
		}
		method, path = http.MethodGet, "/v1/search"
		query = url.Values{"q": {r.Query}}
		setIf(query, "type", r.Type)
		setIf(query, "domain", r.Domain)
		setIf(query, "task_kind", r.TaskKind)
		setIf(query, "release_session_id", r.ReleaseSessionID)
		if r.Limit > 0 {
			query.Set("limit", strconv.Itoa(r.Limit))
		}
	case OpGet:
		m, ok := in.(map[string]string)
		if !ok {
			return badInput(op)
		}
		method, path, query = http.MethodGet, "/v1/knowledge", url.Values{"uri": {m["uri"]}}
	case OpContext:
		method, path, body = http.MethodPost, "/v1/context", in
	case OpReportGap:
		method, path, body = http.MethodPost, "/v1/gaps", in
	case OpSubmitFeedback:
		method, path, body = http.MethodPost, "/v1/feedback", in
	case OpGapStatus:
		m, ok := in.(map[string]string)
		if !ok {
			return badInput(op)
		}
		method, path = http.MethodGet, "/v1/gaps/"+url.PathEscape(m["gap_id"])
	case OpList:
		r, ok := in.(ListRequest)
		if !ok {
			return badInput(op)
		}
		method, path, query = http.MethodGet, "/v1/knowledge", url.Values{}
		setIf(query, "type", r.Type)
		setIf(query, "cursor", r.Cursor)
		if r.Limit > 0 {
			query.Set("limit", strconv.Itoa(r.Limit))
		}
	case OpListGaps:
		r, ok := in.(PageRequest)
		if !ok {
			return badInput(op)
		}
		method, path, query = http.MethodGet, "/v1/gaps", url.Values{}
		setIf(query, "cursor", r.Cursor)
		if r.Limit > 0 {
			query.Set("limit", strconv.Itoa(r.Limit))
		}
	case OpSubmitEvents:
		m, ok := in.(map[string]any)
		if !ok {
			return badInput(op)
		}
		method, path, body = http.MethodPost, "/v1/experience/events", map[string]any{"schema_version": 1, "events": m["events"]}
	default:
		return &Error{Op: string(op), Code: "invalid_request", Message: "unknown operation"}
	}
	target := *b.base
	target.Path, target.RawQuery = path, query.Encode()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return &Error{Op: string(op), Code: "invalid_request", Message: "the request could not be encoded", cause: err}
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return &Error{Op: string(op), Code: "invalid_request", Message: "the request could not be built", cause: err}
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &Error{Op: string(op), Code: "network", Message: "the request did not complete", cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		e := failureFrom(resp.StatusCode, resp.Header, raw)
		e.Op = string(op)
		return e
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBody)).Decode(out); err != nil {
		return &Error{Op: string(op), Code: "invalid_response", Message: "the response could not be decoded", Status: resp.StatusCode, cause: err}
	}
	return nil
}

func setIf(v url.Values, key, value string) {
	if value != "" {
		v.Set(key, value)
	}
}

func badInput(op Op) error {
	return &Error{Op: string(op), Code: "invalid_request", Message: "unexpected input type"}
}
