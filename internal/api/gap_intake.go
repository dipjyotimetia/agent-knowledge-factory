package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api/errcode"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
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
	if s.gapIntake == nil {
		writeError(w, http.StatusServiceUnavailable, "gap intake is not configured")
		return
	}
	var report domain.GapReport
	if err := decodeJSON(w, r, maxGapBody, &report, true); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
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
	gap, err := s.gapIntake.ReportAs(r.Context(), report, fallback, principal)
	var invalid *domain.ReportError
	switch {
	case errors.As(err, &invalid):
		writeInvalidReport(w, err)
		return
	case err != nil:
		if f, ok := errcode.Gap(err); ok {
			writeFailure(w, f)
			return
		}
		s.logError(r, "gap intake", err)
		writeStoreFailure(w, err)
		return
	}
	if s.startGap != nil && principal.WorkspaceID == s.reviewWorkspace {
		target := gap.ID
		if gap.CanonicalID != "" {
			target = gap.CanonicalID
		}
		if err := s.startGap(r.Context(), target); err != nil {
			s.logError(r, "start investigation", err)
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
	receipt := domain.GapReceipt{Gap: gap}
	switch {
	case s.noCurator:
		receipt.Investigation, receipt.Note = domain.InvestigationNotRun, domain.NoCuratorNote
	case s.startGap != nil && principal.WorkspaceID == s.reviewWorkspace:
		receipt.Investigation = domain.InvestigationQueued
	}
	writeJSON(w, http.StatusAccepted, receipt)
}

// maxGapBody bounds a gap report body.
const maxGapBody = 64 << 10

// errTrailingData is a JSON body with more than one value.
var errTrailingData = errors.New("request body has data after the JSON value")

// decodeJSON reads exactly one JSON value of at most limit bytes from the
// request body into dst. strict rejects a field dst does not declare; leave
// it off only where the published schema allows extra fields. A body over the
// limit returns an error that wraps *http.MaxBytesError.
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any, strict bool) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode body: %w", err)
	}
	// Lenient bodies keep the historical behaviour of ignoring what follows
	// the first value. For strict ones, anything after it, even bytes past
	// the limit, is trailing data: the value itself fitted.
	if !strict {
		return nil
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errTrailingData
	}
	return nil
}

// writeInvalidReport answers a report that failed validation with the field
// and a fixed reason. Neither ever holds the submitted value.
func writeInvalidReport(w http.ResponseWriter, err error) {
	var invalid *domain.ReportError
	if !errors.As(err, &invalid) {
		writeCoded(w, http.StatusBadRequest, "invalid_report", "invalid gap report")
		return
	}
	body := map[string]string{
		"code": "invalid_report", "message": "gap report field " + invalid.Field + " " + reasonText[invalid.Reason],
		"request_id": responseRequestID(w), "field": invalid.Field, "reason": invalid.Reason,
	}
	// The allowed values are constants, never the submitted value.
	if invalid.Reason == domain.ReasonInvalidValue {
		switch invalid.Field {
		case "category":
			body["allowed"] = strings.Join(domain.GapCategories(), ",")
		case "severity":
			body["allowed"] = strings.Join(domain.GapSeverities(), ",")
		}
		if allowed := body["allowed"]; allowed != "" {
			body["message"] += "; allowed: " + allowed
		}
	}
	writeJSON(w, http.StatusBadRequest, body)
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
