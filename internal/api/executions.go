package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
)

// executionAccess authenticates a curator or reviewer for the replay read
// routes. An agent never reads them: a comparison says how a candidate release
// performed before it was published. The routes answer 503 until replay
// storage is configured, and answer another workspace's caller as for a
// missing object.
func (s *Server) executionAccess(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	principal, ok := s.principal(w, r)
	if !ok {
		return auth.Principal{}, false
	}
	if principal.Role != auth.RoleCurator && principal.Role != auth.RoleReviewer {
		writeCoded(w, http.StatusForbidden, "forbidden", "this credential may not read execution evaluations")
		return auth.Principal{}, false
	}
	if s.Replay == nil {
		writeCoded(w, http.StatusServiceUnavailable, "execution_replay_unavailable", "execution replay is not configured")
		return auth.Principal{}, false
	}
	if s.Replay.Workspace != principal.WorkspaceID {
		writeCoded(w, http.StatusNotFound, "not_found", "evaluation not found")
		return auth.Principal{}, false
	}
	return principal, true
}

// listExecutions pages comparison metadata by (created_at, id), at most 100 a
// page. A page carries receipts: identifiers, digests, outcomes and stable
// reason codes. It carries no knowledge text, no prompt and no trial detail.
func (s *Server) listExecutions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.executionAccess(w, r); !ok {
		return
	}
	limit, err := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), "100"))
	if err != nil || limit < 1 || limit > 100 {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "limit must be 1 to 100")
		return
	}
	page, err := s.Replay.List(r.Context(), r.URL.Query().Get("cursor"), limit)
	switch {
	case errors.Is(err, replay.ErrInvalidCursor):
		writeCoded(w, http.StatusBadRequest, "invalid_request", "cursor is invalid")
	case writeCancelled(w, err):
	case err != nil:
		s.logError(r, "list executions", err)
		writeCoded(w, http.StatusServiceUnavailable, "execution_replay_unavailable", "execution replay is unavailable")
	default:
		writeJSON(w, http.StatusOK, page)
	}
}

// showExecution returns the metadata and the summary of one comparison: counts,
// rates, case outcomes, invalid trials and safety findings by id and stable
// code. It holds no per-trial rows and no knowledge text.
func (s *Server) showExecution(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.executionAccess(w, r); !ok {
		return
	}
	view, err := s.Replay.Get(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, replay.ErrNotFound):
		writeCoded(w, http.StatusNotFound, "not_found", "evaluation not found")
	case writeCancelled(w, err):
	case err != nil:
		s.logError(r, "show execution", err)
		writeCoded(w, http.StatusServiceUnavailable, "execution_replay_unavailable", "execution replay is unavailable")
	default:
		writeJSON(w, http.StatusOK, view)
	}
}
