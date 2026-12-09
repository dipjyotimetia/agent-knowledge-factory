package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api/errcode"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if s.retrieval == nil {
		writeError(w, http.StatusServiceUnavailable, "search is not configured")
		return
	}
	query := r.URL.Query()
	if query.Has("revision") {
		// Search reads the active release only. A pin it cannot honour is
		// refused, never ignored; release_session_id keeps one release.
		writeError(w, http.StatusBadRequest, "search does not take a revision")
		return
	}
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
		limit = parsed
	}
	resp, err := s.retrieval.Search(r.Context(), principal.WorkspaceID, retrieval.SearchRequest{
		Query: query.Get("q"), Type: query.Get("type"), Limit: limit, Domain: query.Get("domain"),
		TaskKind: query.Get("task_kind"), ReleaseSessionID: query.Get("release_session_id"),
	})
	if err != nil {
		s.writeRetrievalError(w, r, "search", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		retrieval.SearchResponse
		untrusted
	}{resp, marked})
}

// untrusted marks returned knowledge text as data, not instructions, as the
// context bundle and the MCP tools do.
type untrusted struct {
	UntrustedContent bool   `json:"untrusted_content"`
	Notice           string `json:"notice"`
}

var marked = untrusted{UntrustedContent: true, Notice: retrieval.ContextNotice}

// Lister is knowledge.list on the retrieval surface. retrieval.Public
// implements it.
type Lister interface {
	List(ctx context.Context, workspace string, req retrieval.ListRequest) (retrieval.ListResponse, error)
}

// getKnowledge answers GET /v1/knowledge: one item when uri is given, else a
// page of item metadata.
func (s *Server) getKnowledge(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if !r.URL.Query().Has("uri") {
		s.listKnowledge(w, r, principal)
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
		s.logError(r, "get knowledge", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		index.Item
		untrusted
	}{item, marked})
}

// listKnowledge pages the metadata of the approved items of the active
// release in URI order. It holds no body. Titles and descriptions are
// knowledge text, so the page is marked untrusted like a search result.
func (s *Server) listKnowledge(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	lister, ok := s.retrieval.(Lister)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "knowledge list is not configured")
		return
	}
	query := r.URL.Query()
	if query.Has("revision") {
		writeError(w, http.StatusBadRequest, "a list reads the active release only")
		return
	}
	req := retrieval.ListRequest{Type: query.Get("type"), Cursor: query.Get("cursor")}
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
		req.Limit = parsed
		if parsed == 0 {
			req.Limit = -1
		}
	}
	page, err := lister.List(r.Context(), principal.WorkspaceID, req)
	if err != nil {
		s.writeRetrievalError(w, r, "list", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		retrieval.ListResponse
		untrusted
	}{page, marked})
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
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
			return
		}
		writeCoded(w, http.StatusBadRequest, "invalid_request", "request body is not a valid context request")
		return
	}
	bundle, err := s.retrieval.Context(r.Context(), principal.WorkspaceID, req)
	if err != nil {
		s.writeRetrievalError(w, r, "context", err)
		return
	}
	writeJSON(w, http.StatusOK, bundle)
}

// writeRetrievalError maps a retrieval failure to a stable, safe response.
func (s *Server) writeRetrievalError(w http.ResponseWriter, r *http.Request, op string, err error) {
	if f, ok := retrieval.Classify(err); ok {
		writeCoded(w, f.Status, f.Code, f.Message)
		return
	}
	// A cancelled or timed-out request is not a server fault: the answer is
	// unchanged, but it is not logged as an error.
	if !errcode.Cancelled(err) {
		s.logError(r, op, err)
	}
	writeCoded(w, http.StatusInternalServerError, "internal_error", "internal error")
}

// writeUnavailable is returned while the workspace has no safe release to serve.
func writeUnavailable(w http.ResponseWriter) {
	writeCoded(w, http.StatusServiceUnavailable, "retrieval_unavailable", "retrieval is unavailable")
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
