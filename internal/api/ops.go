package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/reviewview"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// GapReader lists and loads gaps inside the caller's workspace. The agent
// methods take the agent ID gaps.AgentKey derives from the credential, the same
// one gap intake stores.
type GapReader interface {
	ListPage(ctx context.Context, workspaceID string, after experience.Cursor, limit int) ([]domain.Gap, error)
	ListForAgent(ctx context.Context, workspaceID, agentID string, after experience.Cursor, limit int) ([]domain.Gap, error)
	Status(ctx context.Context, workspaceID, id string) (domain.Gap, error)
	StatusForAgent(ctx context.Context, workspaceID, id, agentID string) (domain.Gap, error)
}

// Querier runs a workspace-scoped transaction.
type Querier interface {
	WithWorkspace(ctx context.Context, workspaceID string, fn func(context.Context, pgx.Tx) error) error
}

// gapAgent derives the agent ID an agent credential files and reads gaps
// under. A credential without a stable actor ID is refused with 403
// actor_required, as on the experience routes: it has no identity of its own
// to scope its gaps to.
func gapAgent(w http.ResponseWriter, principal auth.Principal) (string, bool) {
	agentID, err := gaps.AgentKey(principal, "")
	if err != nil {
		writeCoded(w, http.StatusForbidden, "actor_required", "a stable actor identity is required")
		return "", false
	}
	return agentID, true
}

func (s *Server) listGaps(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if s.gaps == nil {
		writeError(w, http.StatusServiceUnavailable, "gap store is not configured")
		return
	}
	q := r.URL.Query()
	after, cursorErr := experience.ParseCursor(q.Get("cursor"))
	limit, limitErr := strconv.Atoi(defaultString(q.Get("limit"), strconv.Itoa(gaps.DefaultListPage)))
	if cursorErr != nil || limitErr != nil || limit < 1 || limit > gaps.MaxListPage {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "a cursor or limit is invalid")
		return
	}
	var items []domain.Gap
	var err error
	if principal.Role == auth.RoleAgent {
		agentID, ok := gapAgent(w, principal)
		if !ok {
			return
		}
		items, err = s.gaps.ListForAgent(r.Context(), principal.WorkspaceID, agentID, after, limit)
	} else {
		items, err = s.gaps.ListPage(r.Context(), principal.WorkspaceID, after, limit)
	}
	if errors.Is(err, gaps.ErrInvalidCursor) {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "a cursor or limit is invalid")
		return
	}
	if writeCancelled(w, err) {
		return
	}
	if err != nil {
		s.logError(r, "list gaps", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if items == nil {
		items = []domain.Gap{}
	}
	for i := range items {
		items[i].Report.TraceRef = nil
	}
	// Gap text was written by agents: the page carries the same
	// untrusted-content marker as MCP and the SDK.
	body := map[string]any{"gaps": items, "untrusted_content": true, "notice": domain.GapNotice}
	if len(items) == limit {
		body["next_cursor"] = gaps.GapCursor(items[len(items)-1]).String()
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) showGap(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if s.gaps == nil {
		writeError(w, http.StatusServiceUnavailable, "gap store is not configured")
		return
	}
	var agentID string
	if principal.Role == auth.RoleAgent {
		if agentID, ok = gapAgent(w, principal); !ok {
			return
		}
	}
	id := r.PathValue("id")
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		// A malformed id names no gap: the same answer as a missing one.
		writeError(w, http.StatusNotFound, "gap not found")
		return
	}
	var gap domain.Gap
	var err error
	if agentID != "" {
		gap, err = s.gaps.StatusForAgent(r.Context(), principal.WorkspaceID, id, agentID)
	} else {
		gap, err = s.gaps.Status(r.Context(), principal.WorkspaceID, id)
	}
	if err != nil {
		if errors.Is(err, postgres.ErrNotFound) || errors.Is(err, gaps.ErrNotFound) {
			writeError(w, http.StatusNotFound, "gap not found")
			return
		}
		if writeCancelled(w, err) {
			return
		}
		s.logError(r, "gap status", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	gap.Report.TraceRef = nil
	writeJSON(w, http.StatusOK, domain.Marked(gap))
}

// maxDecisionBody bounds a review decision body.
const maxDecisionBody = 16 << 10

func (s *Server) decideGap(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.principal(w, r)
	if !ok {
		return
	}
	if principal.Role != auth.RoleReviewer && principal.Role != auth.RoleCurator {
		writeError(w, http.StatusForbidden, "reviewer or curator role required")
		return
	}
	if s.reviews == nil && s.publication == nil {
		writeError(w, http.StatusServiceUnavailable, "review signaler is not configured")
		return
	}
	var body struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if !decodeStrictBody(w, r, &body, maxDecisionBody, "decision") {
		return
	}
	// The decision is attributed to the authenticated principal. The reason
	// is stored in the audit log, so it is bounded, refused when it matches a
	// secret pattern and stripped of personal data.
	if len(body.Reason) > domain.MaxReviewReason {
		writeError(w, http.StatusBadRequest, "reason is too long")
		return
	}
	if len(policy.ScanSecrets("reason", body.Reason)) > 0 {
		writeError(w, http.StatusBadRequest, "reason matches a secret pattern")
		return
	}
	actor := principal.Actor()
	requestID, _ := r.Context().Value(requestIDContextKey{}).(string)
	signal := domain.ReviewSignal{Reason: policy.RedactPII(body.Reason), Actor: actor, Role: principal.Role, RequestID: requestID}
	switch body.Action {
	case "reject":
		// The curator proposes; only a reviewer may reject.
		if principal.Role != auth.RoleReviewer {
			writeError(w, http.StatusForbidden, "reviewer role required to reject")
			return
		}
		signal.Rejected = true
	case "merged":
		// The release queue reads the merge commit from the forge and
		// verifies it on the default branch. A caller cannot name one.
		signal.Merged = true
	default:
		writeError(w, http.StatusBadRequest, "action must be reject or merged")
		return
	}
	scope := s.reviewWorkspace
	if s.publication != nil {
		scope = s.publication.Workspace
	}
	if scope != "" && principal.WorkspaceID != scope {
		writeError(w, http.StatusForbidden, "workspace rejected")
		return
	}
	if parsed, err := uuid.Parse(r.PathValue("id")); err != nil || parsed.String() != r.PathValue("id") {
		// A malformed id names no gap; it never reaches a signal or a release.
		writeError(w, http.StatusNotFound, "gap not found")
		return
	}
	if s.publication != nil && signal.Merged {
		id, err := s.publication.RequestRelease(r.Context(), publication.Request{Trigger: "pr-merge", GapID: r.PathValue("id")})
		if err != nil {
			s.writeReleaseError(w, r, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending", "operation_id": id})
		return
	}
	if s.reviews == nil {
		writeError(w, http.StatusServiceUnavailable, "review signaler unavailable")
		return
	}
	// A rejection is persisted, attributed and audited before this answers;
	// the workflow is only woken to act on it.
	if err := s.reviews.Signal(r.Context(), r.PathValue("id"), signal); err != nil {
		switch {
		case errors.Is(err, domain.ErrNoReview):
			writeError(w, http.StatusNotFound, "no proposal awaits review for this gap")
		case errors.Is(err, domain.ErrReviewClosed):
			writeError(w, http.StatusConflict, "proposal already merged")
		default:
			s.writeReleaseError(w, r, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "signaled"})
}

// reviewAccess authenticates a curator or reviewer for the review routes,
// which answer 503 until a database is configured.
func (s *Server) reviewAccess(w http.ResponseWriter, r *http.Request) (auth.Principal, *reviewview.Reader, bool) {
	principal, ok := s.principal(w, r)
	if !ok {
		return auth.Principal{}, nil, false
	}
	if principal.Role != auth.RoleCurator && principal.Role != auth.RoleReviewer {
		writeError(w, http.StatusForbidden, "forbidden")
		return auth.Principal{}, nil, false
	}
	if s.db == nil {
		writeError(w, http.StatusServiceUnavailable, "database is not configured")
		return auth.Principal{}, nil, false
	}
	return principal, &reviewview.Reader{DB: s.db}, true
}

func (s *Server) listProposals(w http.ResponseWriter, r *http.Request) {
	principal, reader, ok := s.reviewAccess(w, r)
	if !ok {
		return
	}
	listReview(s, w, r, "proposals", principal.WorkspaceID, reader.Proposals)
}

func (s *Server) listEvaluations(w http.ResponseWriter, r *http.Request) {
	principal, reader, ok := s.reviewAccess(w, r)
	if !ok {
		return
	}
	listReview(s, w, r, "evaluations", principal.WorkspaceID, reader.Evaluations)
}

// listReview answers one page of a review list under key.
func listReview[T any](s *Server, w http.ResponseWriter, r *http.Request, key, workspace string,
	load func(context.Context, string, experience.Cursor, int) ([]T, experience.Cursor, error)) {
	after, cursorErr := uuidCursor(r.URL.Query().Get("cursor"))
	limit, limitErr := strconv.Atoi(defaultString(r.URL.Query().Get("limit"), strconv.Itoa(reviewview.DefaultPage)))
	if cursorErr != nil || limitErr != nil || limit < 1 || limit > reviewview.MaxPage {
		writeCoded(w, http.StatusBadRequest, "invalid_request", "a cursor or limit is invalid")
		return
	}
	rows, next, err := load(r.Context(), workspace, after, limit)
	if writeCancelled(w, err) {
		return
	}
	if err != nil {
		s.logError(r, "list "+key, err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	body := map[string]any{key: rows}
	if !next.IsZero() {
		body["next_cursor"] = next.String()
	}
	writeJSON(w, http.StatusOK, body)
}

// uuidCursor decodes the cursor of a list ordered by (time, UUID). A cursor
// that names no UUID is the caller's mistake: it is refused here with 400, not
// by the database, whose error would read as an outage.
func uuidCursor(raw string) (experience.Cursor, error) {
	after, err := experience.ParseCursor(raw)
	if err != nil || after.IsZero() {
		return after, err
	}
	if parsed, err := uuid.Parse(after.ID); err != nil || parsed.String() != after.ID {
		return experience.Cursor{}, reviewview.ErrInvalidCursor
	}
	return after, nil
}

func (s *Server) writeReleaseError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, publication.ErrUnmapped):
		writeCoded(w, http.StatusNotFound, "unmapped_pull_request", "unmapped pull request")
	case errors.Is(err, publication.ErrIdentity):
		writeCoded(w, http.StatusForbidden, "identity_rejected", "forge identity rejected")
	case writeCancelled(w, err):
	default:
		s.logError(r, "release enqueue", err)
		writeError(w, http.StatusBadGateway, "release enqueue failed")
	}
}
