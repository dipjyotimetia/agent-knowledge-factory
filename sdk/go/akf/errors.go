package akf

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Error is a failure reported by the service or by the transport. It carries a
// stable machine code and a safe message. It never holds a token, a request
// body or the text you sent.
type Error struct {
	// Code is a stable machine code such as revision_changed, rate_limited,
	// insufficient_scope, not_found or retrieval_unavailable.
	Code    string
	Message string
	// Status is the HTTP status, or 0 when the failure was not an HTTP status.
	Status    int
	RequestID string
	// RetryAfter is the server's hint, when it gave one.
	RetryAfter time.Duration
	// Op is the operation that failed.
	Op    string
	cause error
}

// Unwrap returns the underlying transport error, if any, for diagnosis. Its
// text is not part of Error().
func (e *Error) Unwrap() error { return e.cause }

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("akf")
	if e.Op != "" {
		b.WriteString(" " + e.Op)
	}
	b.WriteString(": " + e.Code)
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " (request %s)", e.RequestID)
	}
	return b.String()
}

// Is lets errors.Is match an Error against a sentinel such as ErrRevisionChanged.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok || t == nil {
		return false
	}
	return t.Code == e.Code || (t.Code == "forbidden" && e.Code == "insufficient_scope") ||
		(t.Code == "unavailable" && unavailableCodes[e.Code]) ||
		(t.Code == "invalid_request" && (e.Code == "invalid_report" || e.Code == "invalid_batch"))
}

var unavailableCodes = map[string]bool{
	"unavailable": true, "retrieval_unavailable": true, "store_unavailable": true, "authorization_unavailable": true,
	"vector_unavailable": true, "experience_disabled": true, "feedback_unavailable": true,
}

// Retryable reports whether repeating the same request may succeed.
func (e *Error) Retryable() bool {
	switch e.Status {
	case 429, 502, 503, 504:
		return true
	}
	return e.Code == "rate_limited" || e.Code == "too_many_requests" || e.Code == "store_unavailable" || e.Code == "network"
}

// Sentinels for errors.Is.
var (
	ErrUnauthenticated  = &Error{Code: "unauthenticated"}
	ErrForbidden        = &Error{Code: "forbidden"}
	ErrNotFound         = &Error{Code: "not_found"}
	ErrRateLimited      = &Error{Code: "rate_limited"}
	ErrRevisionChanged  = &Error{Code: "revision_changed"}
	ErrUnavailable      = &Error{Code: "unavailable"}
	ErrInvalidRequest   = &Error{Code: "invalid_request"}
	ErrIdempotencyReuse = &Error{Code: "idempotency_conflict"}
	ErrSecretDetected   = &Error{Code: "secret_detected"}
)

// ErrInsecureURL means BaseURL is not https and not a loopback address.
var ErrInsecureURL = errors.New("akf: base URL must be https (plain http is accepted only for a loopback host)")

// ErrNoToken means the token provider returned an empty token.
var ErrNoToken = errors.New("akf: the token provider returned no token")

// EventsRejectedError reports events the server refused. The others in the
// batch were accepted. A rejected event is not retried: its Reason is a stable
// code that names the field class, never your text.
type EventsRejectedError struct {
	Receipts []EventReceipt
}

func (e *EventsRejectedError) Error() string {
	reasons := make([]string, 0, len(e.Receipts))
	for _, r := range e.Receipts {
		reasons = append(reasons, r.Reason)
	}
	return fmt.Sprintf("akf: %d event(s) rejected: %s", len(e.Receipts), strings.Join(reasons, ","))
}

// codeFromStatus names a status the server answered without a code.
func codeFromStatus(status int) string {
	switch status {
	case 400:
		return "invalid_request"
	case 401:
		return "unauthenticated"
	case 403:
		return "forbidden"
	case 404:
		return "not_found"
	case 405:
		return "method_not_allowed"
	case 409:
		return "conflict"
	case 413:
		return "payload_too_large"
	case 415:
		return "unsupported_media_type"
	case 429:
		return "rate_limited"
	case 500:
		return "internal_error"
	case 502, 503, 504:
		return "unavailable"
	}
	if status >= 500 {
		return "server_error"
	}
	return "error"
}

// parseToolError turns the text of an MCP tool error into an Error. The server
// writes tool errors as "code: message" or "<noun> rejected: code". The text is
// server-authored and safe; it is bounded and never mixed with caller input.
func parseToolError(op, text string) *Error {
	text = strings.TrimSpace(text)
	if len(text) > 300 {
		text = text[:300]
	}
	e := &Error{Op: op, Message: text, Code: "tool_error"}
	switch {
	case strings.HasPrefix(text, "workspace does not match"):
		e.Code = "workspace_mismatch"
	case strings.Contains(text, " rejected: "):
		_, code, _ := strings.Cut(text, " rejected: ")
		if code, _, _ = strings.Cut(code, " "); isCode(code) {
			e.Code, e.Message = code, ""
		}
	case strings.Contains(text, "not found"):
		e.Code = "not_found"
	default:
		if code, rest, ok := strings.Cut(text, ": "); ok && isCode(code) {
			e.Code, e.Message = code, rest
		}
	}
	if e.Code == "retrieval_unavailable" || e.Code == "vector_unavailable" || e.Code == "store_unavailable" {
		e.Status = 503
	}
	if e.Code == "invalid_request" || e.Code == "invalid_report" || e.Code == "invalid_batch" {
		e.Status = 400
	}
	return e
}

func isCode(s string) bool {
	if s == "" || len(s) > 48 {
		return false
	}
	for i, r := range s {
		if (r < 'a' || r > 'z') && r != '_' && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}
