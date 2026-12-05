package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if s.knowledge == nil {
		writeError(w, http.StatusServiceUnavailable, "search is not configured")
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
		limit = parsed
	}
	query := r.URL.Query()
	if s.retrieval != nil && query.Get("revision") == "" {
		// An explicit revision keeps its earlier meaning (it must equal the
		// active SHA) and is answered by the whole-item search below.
		resp, err := s.retrieval.Search(r.Context(), principal.WorkspaceID, retrieval.SearchRequest{
			Query: query.Get("q"), Type: query.Get("type"), Limit: limit, Domain: query.Get("domain"),
			TaskKind: query.Get("task_kind"), ReleaseSessionID: query.Get("release_session_id"),
		})
		if err != nil {
			s.writeRetrievalError(w, "search", err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			retrieval.SearchResponse
			untrusted
		}{resp, marked})
		return
	}
	hits, err := s.knowledge.SearchRevision(r.Context(), principal.WorkspaceID, r.URL.Query().Get("q"), r.URL.Query().Get("type"), limit, r.URL.Query().Get("revision"))
	if errors.Is(err, index.ErrNotFound) {
		writeError(w, http.StatusNotFound, "knowledge item not found")
		return
	}
	if errors.Is(err, index.ErrInvalidQuery) {
		writeError(w, http.StatusBadRequest, "query is required")
		return
	}
	if errors.Is(err, index.ErrUnavailable) {
		writeUnavailable(w)
		return
	}
	if err != nil {
		s.log.Error("search", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Results []index.Hit `json:"results"`
		untrusted
	}{hits, marked})
}

// untrusted marks returned knowledge text as data, not instructions, as the
// context bundle and the MCP tools do.
type untrusted struct {
	UntrustedContent bool   `json:"untrusted_content"`
	Notice           string `json:"notice"`
}

var marked = untrusted{UntrustedContent: true, Notice: retrieval.ContextNotice}

func (s *Server) getKnowledge(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if s.knowledge == nil {
		writeError(w, http.StatusServiceUnavailable, "search is not configured")
		return
	}
	item, err := s.knowledge.Get(r.Context(), principal.WorkspaceID, r.URL.Query().Get("uri"), r.URL.Query().Get("revision"))
	if errors.Is(err, index.ErrNotFound) {
		writeError(w, http.StatusNotFound, "knowledge item not found")
		return
	}
	if errors.Is(err, index.ErrUnavailable) {
		writeUnavailable(w)
		return
	}
	if err != nil {
		s.log.Error("get knowledge", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		index.Item
		untrusted
	}{item, marked})
}

const maxContextBody = 16 << 10

// context answers POST /v1/context: bounded, cited, untrusted text for a query
// at the active release. The workspace comes from the credential. The body names
// no workspace, release or revision to read: release_session_id can only keep
// an agent on the release it started on.
func (s *Server) context(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if s.retrieval == nil {
		writeError(w, http.StatusServiceUnavailable, "context is not configured")
		return
	}
	var req retrieval.ContextRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxContextBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
			return
		}
		writeCoded(w, http.StatusBadRequest, "invalid_request", "request body is not a valid context request")
		return
	}
	bundle, err := s.retrieval.Context(r.Context(), principal.WorkspaceID, req)
	if err != nil {
		s.writeRetrievalError(w, "context", err)
		return
	}
	writeJSON(w, http.StatusOK, bundle)
}

// writeRetrievalError maps a retrieval failure to a stable, safe response. The
// legacy error field is kept for clients that read it.
func (s *Server) writeRetrievalError(w http.ResponseWriter, op string, err error) {
	if f, ok := retrieval.Classify(err); ok {
		writeCoded(w, f.Status, f.Code, f.Message)
		return
	}
	s.log.Error(op, "err", err)
	writeCoded(w, http.StatusInternalServerError, "internal_error", "internal error")
}

// writeUnavailable is returned while the workspace has no safe release to serve.
func writeUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "retrieval is unavailable", "code": "retrieval_unavailable"})
}

func (s *Server) principal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	principal, ok := auth.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return auth.Principal{}, false
	}
	if err := auth.RequireWorkspace(principal, r.URL.Query().Get("workspace_id")); err != nil {
		writeError(w, http.StatusForbidden, "workspace does not match credential")
		return auth.Principal{}, false
	}
	return principal, true
}
