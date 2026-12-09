package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api/errcode"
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
// writeFailure renders a classified refusal, with its Retry-After when set.
func writeFailure(w http.ResponseWriter, f errcode.Failure) {
	if f.RetryAfter != "" {
		w.Header().Set("Retry-After", f.RetryAfter)
	}
	writeCoded(w, f.Status, f.Code, f.Message)
}

// writeCancelled answers a request whose context ended with the cancelled
// failure, without logging it as a server error, and reports whether it did.
// Handlers call it before logging an unclassified store error.
func writeCancelled(w http.ResponseWriter, err error) bool {
	if !errcode.Cancelled(err) {
		return false
	}
	writeFailure(w, errcode.CancelledFailure())
	return true
}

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
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "experience batch is too large")
		return
	}
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_batch", "experience batch could not be read")
		return
	}
	result, err := s.Experience.IngestNative(r.Context(), principal, raw)
	if err != nil {
		s.experienceError(w, r, err)
		return
	}
	accepted, duplicate, rejected := result.Counts()
	writeJSON(w, http.StatusOK, map[string]any{
		"batch_id": result.BatchID,
		"receipts": result.Receipts,
		"counts":   map[string]int{"accepted": accepted, "duplicate": duplicate, "rejected": rejected},
	})
}

func (s *Server) experienceError(w http.ResponseWriter, r *http.Request, err error) {
	if f, ok := errcode.Experience(err); ok {
		writeFailure(w, f)
		return
	}
	s.logError(r, "experience store", err)
	w.Header().Set("Retry-After", "5")
	writeCoded(w, http.StatusServiceUnavailable, "store_unavailable", "experience store is unavailable; retry with the same event IDs")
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
		s.experienceError(w, r, err)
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
		s.experienceError(w, r, err)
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
		s.experienceError(w, r, err)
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
