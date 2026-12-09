package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
)

// learningAccess authenticates a curator or reviewer for the candidate routes.
// Agents never read candidates: a candidate is a hypothesis about agents. The
// routes answer 503 learning_disabled until discovery is configured on for the
// caller's workspace.
func (s *Server) learningAccess(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	principal, ok := s.principal(w, r)
	if !ok {
		return auth.Principal{}, false
	}
	if principal.Role != auth.RoleCurator && principal.Role != auth.RoleReviewer {
		writeCoded(w, http.StatusForbidden, "forbidden", "this credential may not read learning candidates")
		return auth.Principal{}, false
	}
	if !s.Learning.Enabled() {
		writeCoded(w, http.StatusServiceUnavailable, "learning_disabled", "learning discovery is not enabled")
		return auth.Principal{}, false
	}
	if s.Learning.WorkspaceID != principal.WorkspaceID {
		// The service is bound to one workspace. Another workspace's caller
		// gets the same answer as for a missing object.
		writeCoded(w, http.StatusNotFound, "not_found", "learning candidate not found")
		return auth.Principal{}, false
	}
	return principal, true
}

// listLearningCandidates pages candidate metadata by (created_at, id), at most
// 100 per page, filtered by status and kind. Responses carry identifiers,
// enumerated reasons and counts. They carry no run text and no correction text.
func (s *Server) listLearningCandidates(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.learningAccess(w, r); !ok {
		return
	}
	q := r.URL.Query()
	filter, filterErr := discovery.ParseFilter(q.Get("status"), q.Get("kind"))
	after, cursorErr := experience.ParseCursor(q.Get("cursor"))
	limit, limitErr := strconv.Atoi(defaultString(q.Get("limit"), "100"))
	if filterErr != nil || cursorErr != nil || limitErr != nil || limit < 1 || limit > 100 {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "status, kind, cursor or limit is invalid")
		return
	}
	views, err := s.Learning.List(r.Context(), filter, after, limit)
	if err != nil {
		s.learningError(w, r, err)
		return
	}
	if views == nil {
		views = []discovery.View{}
	}
	body := map[string]any{"candidates": views}
	if len(views) == limit {
		body["next_cursor"] = discovery.ViewCursor(views[len(views)-1]).String()
	}
	writeJSON(w, http.StatusOK, body)
}

// showLearningCandidate returns one candidate with its evidencing event IDs.
func (s *Server) showLearningCandidate(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.learningAccess(w, r); !ok {
		return
	}
	detail, err := s.Learning.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.learningError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) learningError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, discovery.ErrNotFound):
		writeCoded(w, http.StatusNotFound, "not_found", "learning candidate not found")
	case errors.Is(err, discovery.ErrInvalidInput):
		writeCoded(w, http.StatusBadRequest, "invalid_request", "status, kind, cursor or limit is invalid")
	case writeCancelled(w, err):
	default:
		s.logError(r, "learning store", err)
		w.Header().Set("Retry-After", "5")
		writeCoded(w, http.StatusServiceUnavailable, "store_unavailable", "learning store is unavailable")
	}
}
