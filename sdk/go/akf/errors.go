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
	Op string
	// Field and Reason name the rejected report field and why, for code
	// invalid_report. Reason is required, too_long, too_many or invalid_value.
	Field  string
	Reason string
	// Allowed lists the values the field takes, when it has a fixed set.
	Allowed []string
	// GapID is the gap that was stored, for code investigation_unavailable:
	// the report is recorded and a retry with the same client_event_id
	// returns it.
	GapID string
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
	return t.Code == e.Code || (t.Code == "forbidden" && (e.Code == "insufficient_scope" || e.Code == "actor_required")) ||
		(t.Code == "unavailable" && unavailableCodes[e.Code]) ||
		(t.Code == "not_found" && e.Code == "trace_not_found") ||
		(t.Code == "invalid_request" && (e.Code == "invalid_report" || e.Code == "invalid_batch"))
}

var unavailableCodes = map[string]bool{
	"unavailable": true, "retrieval_unavailable": true, "store_unavailable": true, "authorization_unavailable": true,
	"vector_unavailable": true, "experience_disabled": true, "feedback_unavailable": true,
	"investigation_unavailable": true, "timeout": true, "profile_disabled": true,
}

// Retryable reports whether repeating the same request may succeed.
// experience_disabled, profile_disabled and daily_limit are not transient: a
// retry fails the same way until an operator changes configuration or the day
// ends.
func (e *Error) Retryable() bool {
	if e.Code == "experience_disabled" || e.Code == "profile_disabled" || e.Code == "daily_limit" {
		return false
	}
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
	// ErrExperienceDisabled means the service does not accept run events.
	// It is not retried. WithRun drops the run's events and returns fn's
	// error instead; see Run.ExperienceDisabled.
	ErrExperienceDisabled = &Error{Code: "experience_disabled"}
	// ErrProfileDisabled means the deployment is retrieval-only: gap reports,
	// feedback and other writes that need the full factory are refused. It is
	// not retried. errors.Is(err, ErrUnavailable) also matches it.
	ErrProfileDisabled = &Error{Code: "profile_disabled"}
	// ErrActorRequired means the credential has no stable actor identity,
	// which gap reports and gap reads need. errors.Is(err, ErrForbidden) also
	// matches it.
	ErrActorRequired = &Error{Code: "actor_required"}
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

// setDetail reads the "field=<name> reason=<reason> allowed=<a>,<b>" words of a
// tool error.
func (e *Error) setDetail(detail string) {
	for kv := range strings.FieldsSeq(detail) {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case k == "field" && isField(v):
			e.Field = v
		case k == "reason" && isCode(v):
			e.Reason = v
		case k == "allowed":
			e.setAllowed(strings.Split(v, ","))
		}
	}
}

// setAllowed keeps the values only when each is a plain name.
func (e *Error) setAllowed(values []string) {
	for _, v := range values {
		if !isField(v) {
			return
		}
	}
	e.Allowed = values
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
	case strings.HasPrefix(text, `validating "arguments"`):
		// The MCP library's input-schema check; its text can echo a value
		// the caller sent, so it is not kept.
		e.Code, e.Message = "invalid_request", "the arguments do not match the tool's input schema"
	case strings.Contains(text, " rejected: "):
		_, detail, _ := strings.Cut(text, " rejected: ")
		code, rest, _ := strings.Cut(detail, " ")
		if isCode(code) {
			e.Code, e.Message = code, ""
			e.setDetail(rest)
		}
	default:
		if code, rest, ok := strings.Cut(text, ": "); ok && isCode(code) {
			e.Code, e.Message = code, rest
			if code == "invalid_request" {
				// "...: field=<name> reason=<reason>", built from the tool's
				// input schema; the server never puts a sent value there.
				e.setDetail(rest)
			}
			if code == "investigation_unavailable" {
				// "gap <id> was recorded ..."
				if id, _, ok := strings.Cut(strings.TrimPrefix(rest, "gap "), " "); ok && strings.HasPrefix(rest, "gap ") && isField(id) {
					e.GapID = id
				}
			}
		} else if strings.Contains(text, "not found") {
			e.Code = "not_found"
		}
	}
	e.Status = toolStatus[e.Code]
	if e.Status == 0 && strings.HasPrefix(e.Code, "invalid_") {
		e.Status = 400
	}
	return e
}

// toolStatus is the HTTP status the REST API answers for the same code, so a
// caller sees one Status (and one Retryable) on both transports.
var toolStatus = map[string]int{
	"store_unavailable": 503, "investigation_unavailable": 503, "request_cancelled": 503, "unavailable": 503,
	"retrieval_unavailable": 503, "vector_unavailable": 503, "feedback_unavailable": 503, "experience_disabled": 503,
	"profile_disabled": 503,
	"not_found":        404, "trace_not_found": 404,
	"actor_required": 403, "forbidden": 403, "insufficient_scope": 403,
	"daily_limit": 429, "rate_limited": 429,
	"secret_detected": 400, "payload_too_large": 413, "idempotency_conflict": 409, "revision_changed": 409,
	"internal_error": 500, "unauthenticated": 401,
}

// isField accepts a short identifier: letters, digits, '_', '-' and '.'.
func isField(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.' {
			return false
		}
	}
	return true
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
