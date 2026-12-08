package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/google/uuid"
)

// writeCoded writes the error shape: code, message and request_id. The
// message is fixed text and never echoes input.
func writeCoded(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"code": code, "message": message, "request_id": responseRequestID(w),
	})
}

// responseRequestID is the request ID the middleware set on the response, or a fresh
// one when the handler runs without it.
func responseRequestID(w http.ResponseWriter) string {
	if id := w.Header().Get("X-Request-ID"); id != "" {
		return id
	}
	return uuid.NewString()
}

// experienceAccess authenticates the caller for an experience route. The route
// answers 503 experience_disabled until ingestion is configured on.
func (s *Server) experienceAccess(w http.ResponseWriter, r *http.Request, roles ...string) (auth.Principal, bool) {
	principal, ok := s.principal(w, r)
	if !ok {
		return auth.Principal{}, false
	}
	allowed := false
	for _, role := range roles {
		allowed = allowed || principal.Role == role
	}
	if !allowed {
		writeCoded(w, http.StatusForbidden, "forbidden", "this credential may not use experience ingestion")
		return auth.Principal{}, false
	}
	if !s.Experience.Enabled() {
		writeCoded(w, http.StatusServiceUnavailable, "experience_disabled", "experience ingestion is not enabled")
		return auth.Principal{}, false
	}
	return principal, true
}

// postExperienceEvents accepts a native batch. A batch-level failure persists
// nothing. Otherwise the response is 200 with a receipt per event, and valid
// events are persisted even when other events in the batch are rejected.
func (s *Server) postExperienceEvents(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.experienceAccess(w, r, auth.RoleAgent)
	if !ok {
		return
	}
	limit := s.Experience.Limits().MaxBatchBytes
	if r.ContentLength > limit {
		writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "experience batch is too large")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "experience batch is too large")
		return
	}
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_batch", "experience batch could not be read")
		return
	}
	result, err := s.Experience.IngestNative(r.Context(), principal, raw)
	if err != nil {
		s.experienceError(w, err)
		return
	}
	accepted, duplicate, rejected := result.Counts()
	writeJSON(w, http.StatusOK, map[string]any{
		"batch_id": result.BatchID,
		"receipts": result.Receipts,
		"counts":   map[string]int{"accepted": accepted, "duplicate": duplicate, "rejected": rejected},
	})
}

func (s *Server) experienceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, experience.ErrTooLarge):
		writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "experience batch is too large")
	case errors.Is(err, experience.ErrBatchInvalid), errors.Is(err, experience.ErrTooMany):
		writeCoded(w, http.StatusBadRequest, "invalid_batch", "experience batch is invalid")
	case errors.Is(err, experience.ErrConflict):
		writeCoded(w, http.StatusConflict, "idempotency_conflict", "an event ID was reused with different content")
	case errors.Is(err, experience.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
		writeCoded(w, http.StatusTooManyRequests, "rate_limited", "experience rate limit exceeded")
	case errors.Is(err, experience.ErrForbidden), errors.Is(err, experience.ErrActorRequired):
		writeCoded(w, http.StatusForbidden, "actor_required", "a stable actor identity is required")
	case errors.Is(err, experience.ErrNotFound):
		writeCoded(w, http.StatusNotFound, "not_found", "run not found")
	case errors.Is(err, experience.ErrDisabled):
		writeCoded(w, http.StatusServiceUnavailable, "experience_disabled", "experience ingestion is not enabled")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		w.Header().Set("Retry-After", "1")
		writeCoded(w, http.StatusServiceUnavailable, "request_cancelled", "the request was cancelled; retry with the same event IDs")
	default:
		s.log.Error("experience store", "err", err)
		w.Header().Set("Retry-After", "5")
		writeCoded(w, http.StatusServiceUnavailable, "store_unavailable", "experience store is unavailable; retry with the same event IDs")
	}
}

// scope limits an agent to its own runs. A curator reads the workspace.
func scope(principal auth.Principal) string {
	if principal.Role == auth.RoleCurator {
		return ""
	}
	return principal.ActorID
}

func (s *Server) listExperienceRuns(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.experienceAccess(w, r, auth.RoleAgent, auth.RoleCurator)
	if !ok {
		return
	}
	if principal.Role == auth.RoleAgent && !validActor(principal) {
		writeCoded(w, http.StatusForbidden, "actor_required", "a stable actor identity is required")
		return
	}
	after, err := experience.ParseCursor(r.URL.Query().Get("cursor"))
	limit, limitErr := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limitErr != nil || limit < 1 || limit > 100 {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "cursor or limit is invalid")
		return
	}
	runs, err := s.Experience.Store.ListRuns(r.Context(), principal.WorkspaceID, scope(principal), after, limit)
	if err != nil {
		s.experienceError(w, err)
		return
	}
	body := map[string]any{"runs": nonNilRuns(runs)}
	if len(runs) == limit {
		body["next_cursor"] = experience.RunCursor(runs[len(runs)-1]).String()
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) showExperienceRun(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.experienceAccess(w, r, auth.RoleAgent, auth.RoleCurator)
	if !ok {
		return
	}
	if principal.Role == auth.RoleAgent && !validActor(principal) {
		writeCoded(w, http.StatusForbidden, "actor_required", "a stable actor identity is required")
		return
	}
	run, err := s.Experience.Store.GetRun(r.Context(), principal.WorkspaceID, r.PathValue("run_id"), scope(principal))
	if err != nil {
		s.experienceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) experienceStats(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.experienceAccess(w, r, auth.RoleCurator)
	if !ok {
		return
	}
	stats, err := s.Experience.Store.Stats(r.Context(), principal.WorkspaceID, s.Experience.Now())
	if err != nil {
		s.experienceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stats": stats, "process_metrics": s.Experience.Metrics()})
}

func validActor(p auth.Principal) bool { return p.ActorID != "" }

func defaultString(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func nonNilRuns(runs []experience.Summary) []experience.Summary {
	if runs == nil {
		return []experience.Summary{}
	}
	return runs
}
