package errcode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
)

// The codes are a contract with sdk/go/akf; each wrapped sentinel keeps its
// code and status, and an unknown error is left to the transport.
func TestClassify(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("store: %w", err) }
	for _, tc := range []struct {
		name   string
		fn     func(error) (Failure, bool)
		err    error
		status int
		code   string
	}{
		{"gap trace", Gap, traces.ErrNotFound, http.StatusNotFound, "trace_not_found"},
		{"gap secret", Gap, gaps.ErrSecret, http.StatusBadRequest, "secret_detected"},
		{"gap daily", Gap, gaps.ErrDailyLimit, http.StatusTooManyRequests, "daily_limit"},
		{"gap actor", Gap, gaps.ErrActorRequired, http.StatusForbidden, "actor_required"},
		{"gap cancelled", Gap, context.Canceled, http.StatusServiceUnavailable, CodeCancelled},
		{"feedback input", Feedback, &feedback.InputError{Code: "invalid_revision"}, http.StatusBadRequest, "invalid_revision"},
		{"feedback secret", Feedback, feedback.ErrSecret, http.StatusBadRequest, "secret_detected"},
		{"feedback conflict", Feedback, feedback.ErrConflict, http.StatusConflict, "idempotency_conflict"},
		{"feedback not found", Feedback, feedback.ErrNotFound, http.StatusNotFound, "not_found"},
		{"feedback forbidden", Feedback, feedback.ErrForbidden, http.StatusForbidden, "forbidden"},
		{"feedback cancelled", Feedback, context.Canceled, http.StatusServiceUnavailable, CodeCancelled},
		{"cancelled", func(error) (Failure, bool) { return CancelledFailure(), true }, nil, http.StatusServiceUnavailable, CodeCancelled},
		{"experience large", Experience, experience.ErrTooLarge, http.StatusRequestEntityTooLarge, "payload_too_large"},
		{"experience invalid", Experience, experience.ErrBatchInvalid, http.StatusBadRequest, "invalid_batch"},
		{"experience too many", Experience, experience.ErrTooMany, http.StatusBadRequest, "invalid_batch"},
		{"experience conflict", Experience, experience.ErrConflict, http.StatusConflict, "idempotency_conflict"},
		{"experience rate", Experience, experience.ErrRateLimited, http.StatusTooManyRequests, "rate_limited"},
		{"feedback actor", Feedback, feedback.ErrActorRequired, http.StatusForbidden, "actor_required"},
		{"experience forbidden", Experience, experience.ErrForbidden, http.StatusForbidden, "actor_required"},
		{"experience actor", Experience, experience.ErrActorRequired, http.StatusForbidden, "actor_required"},
		{"experience not found", Experience, experience.ErrNotFound, http.StatusNotFound, "not_found"},
		{"experience disabled", Experience, experience.ErrDisabled, http.StatusServiceUnavailable, "experience_disabled"},
		{"experience deadline", Experience, context.DeadlineExceeded, http.StatusServiceUnavailable, CodeCancelled},
	} {
		f, ok := tc.fn(wrap(tc.err))
		if !ok || f.Status != tc.status || f.Code != tc.code || f.Message == "" {
			t.Fatalf("%s: %+v %v", tc.name, f, ok)
		}
	}
	unknown := errors.New("driver: connection reset")
	for _, fn := range []func(error) (Failure, bool){Gap, Feedback, Experience} {
		if _, ok := fn(unknown); ok {
			t.Fatal("an unknown error was classified")
		}
	}
}
