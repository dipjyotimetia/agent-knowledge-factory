// Package errcode maps gap, feedback and experience errors to the stable
// answers that the HTTP API and the MCP server both give, in the way
// retrieval.Classify does for search. The codes are parsed by sdk/go/akf, so a
// code added here must also be added there.
//
// A Failure never carries caller input: Code and Message are fixed strings.
// An error that is not classified is a store failure, which each transport
// logs and answers itself.
package errcode

import (
	"context"
	"errors"
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
)

// CodeCancelled is the code of a request whose context ended before the store
// answered. The client may retry with the same idempotency key.
const CodeCancelled = "request_cancelled"

// Failure is the stable answer to a refused request. RetryAfter, when set, is
// the HTTP Retry-After value in seconds.
type Failure struct {
	Status     int
	Code       string
	Message    string
	RetryAfter string
}

// Cancelled reports whether err is a cancelled or timed-out request.
func Cancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// CancelledFailure is the answer to a request whose context ended (the client
// went away or its deadline passed) before the store answered. It is not a
// store failure: transports neither log it as an error nor report it as one.
func CancelledFailure() Failure {
	return Failure{Status: http.StatusServiceUnavailable, Code: CodeCancelled, Message: "the request was cancelled", RetryAfter: "1"}
}

// Gap classifies a gap-report error. An invalid report (a
// *domain.ReportError) carries a field and a reason, so each transport renders
// it itself and Gap reports false for it.
func Gap(err error) (Failure, bool) {
	switch {
	case errors.Is(err, traces.ErrNotFound):
		return Failure{Status: http.StatusNotFound, Code: "trace_not_found", Message: "trace not found"}, true
	case errors.Is(err, gaps.ErrSecret):
		return Failure{Status: http.StatusBadRequest, Code: "secret_detected", Message: "gap report contained a secret and was rejected"}, true
	case errors.Is(err, gaps.ErrDailyLimit):
		return Failure{Status: http.StatusTooManyRequests, Code: "daily_limit", Message: "daily limit of new gap reports reached"}, true
	case errors.Is(err, gaps.ErrActorRequired):
		return Failure{Status: http.StatusForbidden, Code: "actor_required", Message: "a stable actor identity is required"}, true
	case Cancelled(err):
		return Failure{Status: http.StatusServiceUnavailable, Code: CodeCancelled, Message: "the request was cancelled; retry with the same client_event_id", RetryAfter: "1"}, true
	}
	return Failure{}, false
}

// Feedback classifies a feedback error.
func Feedback(err error) (Failure, bool) {
	var input *feedback.InputError
	switch {
	case errors.As(err, &input):
		return Failure{Status: http.StatusBadRequest, Code: input.Code, Message: "the feedback request is invalid"}, true
	case errors.Is(err, feedback.ErrSecret):
		return Failure{Status: http.StatusBadRequest, Code: "secret_detected", Message: "the observation contained a secret and was rejected"}, true
	case errors.Is(err, feedback.ErrConflict):
		return Failure{Status: http.StatusConflict, Code: "idempotency_conflict", Message: "the idempotency key was reused with different content"}, true
	case errors.Is(err, feedback.ErrNotFound):
		return Failure{Status: http.StatusNotFound, Code: "not_found", Message: "feedback not found"}, true
	case errors.Is(err, feedback.ErrActorRequired):
		return Failure{Status: http.StatusForbidden, Code: "actor_required", Message: "a stable actor identity is required"}, true
	case errors.Is(err, feedback.ErrForbidden):
		return Failure{Status: http.StatusForbidden, Code: "forbidden", Message: "this credential may not do that"}, true
	case Cancelled(err):
		return Failure{Status: http.StatusServiceUnavailable, Code: CodeCancelled, Message: "the request was cancelled; retry with the same idempotency key", RetryAfter: "1"}, true
	}
	return Failure{}, false
}

// Experience classifies an experience error.
func Experience(err error) (Failure, bool) {
	switch {
	case errors.Is(err, experience.ErrTooLarge):
		return Failure{Status: http.StatusRequestEntityTooLarge, Code: "payload_too_large", Message: "experience batch is too large"}, true
	case errors.Is(err, experience.ErrBatchInvalid), errors.Is(err, experience.ErrTooMany):
		return Failure{Status: http.StatusBadRequest, Code: "invalid_batch", Message: "experience batch is invalid"}, true
	case errors.Is(err, experience.ErrConflict):
		return Failure{Status: http.StatusConflict, Code: "idempotency_conflict", Message: "an event ID was reused with different content"}, true
	case errors.Is(err, experience.ErrRateLimited):
		return Failure{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "experience rate limit exceeded", RetryAfter: "60"}, true
	case errors.Is(err, experience.ErrForbidden), errors.Is(err, experience.ErrActorRequired):
		return Failure{Status: http.StatusForbidden, Code: "actor_required", Message: "a stable actor identity is required"}, true
	case errors.Is(err, experience.ErrNotFound):
		return Failure{Status: http.StatusNotFound, Code: "not_found", Message: "run not found"}, true
	case errors.Is(err, experience.ErrDisabled):
		return Failure{Status: http.StatusServiceUnavailable, Code: "experience_disabled", Message: "experience ingestion is not enabled"}, true
	case Cancelled(err):
		return Failure{Status: http.StatusServiceUnavailable, Code: CodeCancelled, Message: "the request was cancelled; retry with the same event IDs", RetryAfter: "1"}, true
	}
	return Failure{}, false
}
