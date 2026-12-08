package api

import (
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
)

// sourceSignaturePattern is the only shape sources.SignEvent produces.
var sourceSignaturePattern = regexp.MustCompile(`^sha256=[0-9a-f]{64}$`)

func (s *Server) sourceWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "body unreadable")
		return
	}
	if s.SourceEvents == nil || s.SourceEvents.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "source_webhook_unavailable")
		return
	}
	// The route is outside the bearer middleware, so the process binding is
	// checked here, before any database access: a caller-supplied workspace
	// header must not steer this process to another workspace's rows.
	ws := r.Header.Get("X-AKF-Workspace")
	if err := workspace.Allows(s.BoundWorkspace, ws); err != nil {
		writeError(w, http.StatusUnauthorized, "signature rejected")
		return
	}
	// The HMAC key is a per-source reference stored in the database, so the
	// full check needs a read. A signature that cannot be an HMAC-SHA256
	// value is refused first, at no database cost; the timestamp window is
	// checked before the read too (sources.WebhookIngest.Accept).
	if !sourceSignaturePattern.MatchString(r.Header.Get("X-AKF-Signature-256")) {
		writeError(w, http.StatusUnauthorized, "signature rejected")
		return
	}
	result, err := s.SourceEvents.Accept(r.Context(), ws, r.PathValue("id"),
		r.Header.Get("X-AKF-Timestamp"), r.Header.Get("X-AKF-Signature-256"), body)
	switch {
	case errors.Is(err, sources.ErrWebhookRejected):
		writeError(w, http.StatusUnauthorized, "signature rejected")
	case errors.Is(err, sources.ErrWebhookInvalid):
		writeError(w, http.StatusBadRequest, "event rejected")
	case err != nil:
		s.logError(r, "source webhook", err)
		writeError(w, http.StatusServiceUnavailable, "source webhook unavailable")
	case result.Status == "duplicate":
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted", "id": result.ID})
	}
}
