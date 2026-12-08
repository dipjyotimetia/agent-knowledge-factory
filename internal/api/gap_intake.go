package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
)

func (s *Server) reportGap(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if principal.Role != auth.RoleAgent && principal.Role != auth.RoleCurator {
		writeError(w, http.StatusForbidden, "gap intake requires an agent or curator credential")
		return
	}
	// An agent files under its own actor and reads its gaps back under the
	// same key. A curator without an actor keeps the shared "http" channel:
	// curators read every gap of the workspace anyway.
	fallback := "http"
	if principal.Role == auth.RoleAgent {
		fallback = ""
		if _, ok := gapAgent(w, principal); !ok {
			return
		}
	}
	if s.GapIntake == nil {
		writeError(w, http.StatusServiceUnavailable, "gap intake is not configured")
		return
	}
	var report domain.GapReport
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxGapBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil || decoder.Decode(new(any)) != io.EOF {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid gap report")
		return
	}
	if err := auth.RequireWorkspace(principal, report.WorkspaceID); err != nil {
		writeError(w, http.StatusForbidden, "workspace does not match credential")
		return
	}
	report.WorkspaceID = principal.WorkspaceID
	if err := domain.ValidateReport(report); err != nil {
		writeInvalidReport(w, err)
		return
	}
	gap, err := s.GapIntake.ReportAs(r.Context(), report, fallback, principal)
	var invalid *domain.ReportError
	switch {
	case errors.As(err, &invalid):
		writeInvalidReport(w, err)
		return
	case errors.Is(err, traces.ErrNotFound):
		writeCoded(w, http.StatusNotFound, "trace_not_found", "trace not found")
		return
	case errors.Is(err, gaps.ErrSecret):
		writeCoded(w, http.StatusBadRequest, "secret_detected", "gap report contained a secret and was rejected")
		return
	case errors.Is(err, gaps.ErrDailyLimit):
		writeCoded(w, http.StatusTooManyRequests, "daily_limit", "daily limit of new gap reports reached")
		return
	case errors.Is(err, gaps.ErrActorRequired):
		writeCoded(w, http.StatusForbidden, "actor_required", "a stable actor identity is required")
		return
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		w.Header().Set("Retry-After", "1")
		writeCoded(w, http.StatusServiceUnavailable, "request_cancelled", "the request was cancelled; retry with the same client_event_id")
		return
	case err != nil:
		s.log.Error("gap intake", "err", err)
		writeStoreFailure(w, err)
		return
	}
	if s.StartGap != nil && principal.WorkspaceID == s.ReviewWorkspace {
		target := gap.ID
		if gap.CanonicalID != "" {
			target = gap.CanonicalID
		}
		if err := s.StartGap(r.Context(), target); err != nil {
			s.log.Error("start investigation", "err", err)
			// The gap is stored. A retry with the same client_event_id returns
			// it and queues the investigation again.
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"code": "investigation_unavailable", "message": "gap recorded but investigation could not be queued; retry with the same client_event_id",
				"request_id": responseRequestID(w), "gap_id": gap.ID,
			})
			return
		}
	}
	writeJSON(w, http.StatusAccepted, gap)
}

// maxGapBody bounds a gap report body.
const maxGapBody = 64 << 10

// writeInvalidReport answers a report that failed validation with the field
// and a fixed reason. Neither ever holds the submitted value.
func writeInvalidReport(w http.ResponseWriter, err error) {
	var invalid *domain.ReportError
	if !errors.As(err, &invalid) {
		writeCoded(w, http.StatusBadRequest, "invalid_report", "invalid gap report")
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{
		"code": "invalid_report", "message": "gap report field " + invalid.Field + " " + reasonText[invalid.Reason],
		"request_id": responseRequestID(w), "field": invalid.Field, "reason": invalid.Reason,
	})
}

var reasonText = map[string]string{
	domain.ReasonRequired: "is required", domain.ReasonTooLong: "is too long",
	domain.ReasonTooMany: "has too many items", domain.ReasonInvalidValue: "has an invalid value",
}

// writeStoreFailure answers a gap store failure: 503 store_unavailable with
// Retry-After when a retry may succeed, otherwise 500 internal_error, which a
// client does not retry because it would fail the same way.
func writeStoreFailure(w http.ResponseWriter, err error) {
	if gaps.Transient(err) {
		w.Header().Set("Retry-After", "5")
		writeCoded(w, http.StatusServiceUnavailable, "store_unavailable", "gap could not be recorded; retry with the same client_event_id")
		return
	}
	writeCoded(w, http.StatusInternalServerError, "internal_error", "gap could not be recorded")
}
