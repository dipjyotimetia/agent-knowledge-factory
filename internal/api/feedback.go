package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
)

const maxFeedbackBody = 16 << 10

// feedbackRequest is the submission body. The server derives the workspace, the
// actor and the role from the credential. A body that names any of them, or any
// other field, is rejected: DisallowUnknownFields makes a forged actor_id,
// actor_role, workspace_id or authority a 400, never a silent override.
type feedbackRequest struct {
	KnowledgeURI  string `json:"knowledge_uri"`
	Revision      string `json:"revision"`
	Observation   string `json:"observation"`
	AgentRunID    string `json:"agent_run_id"`
	SourceEventID string `json:"source_event_id"`
	Kind          string `json:"kind"`
	Scope         string `json:"scope"`
	ScopeID       string `json:"scope_id"`
	ValidUntil    string `json:"valid_until"`
}

type classificationRequest struct {
	Kind        string `json:"kind"`
	Scope       string `json:"scope"`
	ScopeID     string `json:"scope_id"`
	ValidUntil  string `json:"valid_until"`
	Attest      bool   `json:"attest"`
	ReasonCode  string `json:"reason_code"`
	Note        string `json:"note"`
	PolicyOwner string `json:"policy_owner"`
}

type dismissalRequest struct {
	ReasonCode string `json:"reason_code"`
	Note       string `json:"note"`
}

func decodeStrict(w http.ResponseWriter, r *http.Request, into any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFeedbackBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "feedback request is too large")
		return false
	}
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "feedback request could not be read")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "feedback request has an unknown or invalid field")
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "feedback request has trailing data")
		return false
	}
	return true
}

// feedbackAccess authenticates a caller for a feedback route. The route answers
// 503 feedback_unavailable when there is no store.
func (s *Server) feedbackAccess(w http.ResponseWriter, r *http.Request, roles ...string) (auth.Principal, bool) {
	principal, ok := s.principal(w, r)
	if !ok {
		return auth.Principal{}, false
	}
	allowed := false
	for _, role := range roles {
		allowed = allowed || principal.Role == role
	}
	if !allowed {
		writeCoded(w, http.StatusForbidden, "forbidden", "this credential may not use this feedback route")
		return auth.Principal{}, false
	}
	if s.Feedback == nil || s.Feedback.DB == nil {
		writeCoded(w, http.StatusServiceUnavailable, "feedback_unavailable", "feedback is not available")
		return auth.Principal{}, false
	}
	return principal, true
}

func (s *Server) feedbackError(w http.ResponseWriter, err error) {
	var input *feedback.InputError
	switch {
	case errors.As(err, &input):
		writeCoded(w, http.StatusBadRequest, input.Code, "the feedback request is invalid")
	case errors.Is(err, feedback.ErrSecret):
		writeCoded(w, http.StatusBadRequest, "secret_detected", "the observation contained a secret and was rejected")
	case errors.Is(err, feedback.ErrConflict):
		writeCoded(w, http.StatusConflict, "idempotency_conflict", "the idempotency key was reused with different content")
	case errors.Is(err, feedback.ErrNotFound):
		writeCoded(w, http.StatusNotFound, "not_found", "feedback not found")
	case errors.Is(err, feedback.ErrForbidden):
		writeCoded(w, http.StatusForbidden, "forbidden", "this credential may not do that")
	default:
		s.log.Error("feedback store", "err", err)
		w.Header().Set("Retry-After", "5")
		writeCoded(w, http.StatusServiceUnavailable, "store_unavailable", "feedback store is unavailable")
	}
}

// postFeedback records one observation for the authenticated caller. The
// response is the caller's own acknowledgement and nothing about how it was
// classified.
func (s *Server) postFeedback(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.feedbackAccess(w, r, auth.RoleAgent, auth.RoleCurator, auth.RoleReviewer)
	if !ok {
		return
	}
	var req feedbackRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	ack, err := s.Feedback.Submit(r.Context(), feedback.Submission{
		WorkspaceID: principal.WorkspaceID, Principal: principal, Channel: feedback.ChannelHTTP,
		KnowledgeURI: req.KnowledgeURI, Revision: req.Revision, Observation: req.Observation, RunID: req.AgentRunID,
		SourceEventID: req.SourceEventID, Hints: feedback.Hints{Kind: req.Kind, Scope: req.Scope, ScopeID: req.ScopeID, ValidUntil: req.ValidUntil},
	})
	if err != nil {
		s.feedbackError(w, err)
		return
	}
	status := http.StatusCreated
	if ack.Duplicate {
		status = http.StatusOK
	}
	writeJSON(w, status, ack)
}

// listFeedback pages classified feedback for a curator or reviewer.
func (s *Server) listFeedback(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.feedbackAccess(w, r, auth.RoleCurator, auth.RoleReviewer)
	if !ok {
		return
	}
	q := r.URL.Query()
	filter := feedback.Filter{Kind: feedback.Kind(q.Get("kind")), Scope: feedback.Scope(q.Get("scope")), Status: feedback.Status(q.Get("status")),
		Authority: feedback.Authority(q.Get("authority")), Channel: feedback.Channel(q.Get("channel")), Disposition: feedback.Disposition(q.Get("disposition")),
		URI: q.Get("knowledge_uri"), RunID: q.Get("run_id")}
	after, cursorErr := experience.ParseCursor(q.Get("cursor"))
	limit, limitErr := strconv.Atoi(defaultString(q.Get("limit"), "100"))
	if !filter.Valid() || cursorErr != nil || limitErr != nil || limit < 1 || limit > feedback.MaxListPage {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "a filter, cursor or limit is invalid")
		return
	}
	records, err := s.Feedback.List(r.Context(), principal.WorkspaceID, filter, after, limit)
	if err != nil {
		s.feedbackError(w, err)
		return
	}
	if records == nil {
		records = []feedback.Record{}
	}
	body := map[string]any{"feedback": records}
	if len(records) == limit {
		body["next_cursor"] = feedback.RecordCursor(records[len(records)-1]).String()
	}
	writeJSON(w, http.StatusOK, body)
}

// showFeedback returns the full record to a curator or reviewer. An agent gets
// only its own acknowledgement. Another actor's feedback, and feedback of
// another workspace, is not found.
func (s *Server) showFeedback(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.feedbackAccess(w, r, auth.RoleAgent, auth.RoleCurator, auth.RoleReviewer)
	if !ok {
		return
	}
	if principal.Role == auth.RoleAgent {
		ack, err := s.Feedback.Acknowledge(r.Context(), principal.WorkspaceID, principal.ActorID, r.PathValue("id"))
		if err != nil {
			s.feedbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ack)
		return
	}
	rec, err := s.Feedback.Get(r.Context(), principal.WorkspaceID, r.PathValue("id"))
	if err != nil {
		s.feedbackError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// classifyFeedback records a reviewer's classification or attestation with a
// reason. It is not Git merge authority and publishes nothing. The reviewer is
// the authenticated principal.
func (s *Server) classifyFeedback(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.feedbackAccess(w, r, auth.RoleReviewer)
	if !ok {
		return
	}
	var req classificationRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	decision := feedback.Decision{Kind: feedback.Kind(req.Kind), Scope: feedback.Scope(req.Scope), ScopeID: req.ScopeID, Attest: req.Attest,
		ReasonCode: req.ReasonCode, Note: req.Note, PolicyOwner: req.PolicyOwner}
	if req.ValidUntil != "" {
		until, err := time.Parse(time.RFC3339, req.ValidUntil)
		if err != nil {
			writeCoded(w, http.StatusBadRequest, "invalid_request", "valid_until must be RFC 3339")
			return
		}
		until = until.UTC()
		decision.ValidUntil = &until
	}
	rec, err := s.Feedback.Decide(r.Context(), feedback.Reviewer{WorkspaceID: principal.WorkspaceID, ActorID: principal.ActorID, Role: principal.Role},
		r.PathValue("id"), decision)
	if err != nil {
		s.feedbackError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// dismissFeedback closes an observation so it is never offered again.
func (s *Server) dismissFeedback(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.feedbackAccess(w, r, auth.RoleReviewer)
	if !ok {
		return
	}
	var req dismissalRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	rec, err := s.Feedback.Dismiss(r.Context(), feedback.Reviewer{WorkspaceID: principal.WorkspaceID, ActorID: principal.ActorID, Role: principal.Role},
		r.PathValue("id"), req.ReasonCode, req.Note)
	if err != nil {
		s.feedbackError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}
