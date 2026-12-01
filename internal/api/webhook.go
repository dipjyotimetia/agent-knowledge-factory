package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
)

// Sign returns the GitHub X-Hub-Signature-256 value for body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// SignatureOK compares a webhook signature in constant time.
func SignatureOK(secret string, body []byte, header string) bool {
	if secret == "" || header == "" {
		return false
	}
	expected := Sign(secret, body)
	return hmac.Equal([]byte(expected), []byte(header))
}

// ReviewSignaler delivers a review or head-change signal to the curator workflow.
type ReviewSignaler interface {
	Signal(ctx context.Context, gapID string, signal workflows.ReviewSignal) error
	Reconcile(ctx context.Context) error
}

func (s *Server) githubWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "body unreadable")
		return
	}
	if !SignatureOK(s.WebhookSecret, body, r.Header.Get("X-Hub-Signature-256")) {
		writeError(w, http.StatusUnauthorized, "signature rejected")
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if delivery == "" {
		writeError(w, http.StatusBadRequest, "delivery id is required")
		return
	}
	if s.Publication == nil {
		writeError(w, http.StatusServiceUnavailable, "release_queue_unavailable")
		return
	}
	s.enqueueWebhook(w, r, delivery, body)
}

func (s *Server) enqueueWebhook(w http.ResponseWriter, r *http.Request, delivery string, raw []byte) {
	var event struct {
		Action     string `json:"action"`
		Ref        string `json:"ref"`
		After      string `json:"after"`
		Number     int    `json:"number"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		PullRequest struct {
			Merged bool `json:"merged"`
			Head   struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		writeError(w, http.StatusBadRequest, "json rejected")
		return
	}
	identity := s.Publication.Identity
	if !strings.EqualFold(event.Repository.FullName, identity.Repository) || event.Installation.ID <= 0 ||
		strconv.FormatInt(event.Installation.ID, 10) != identity.Installation {
		writeError(w, http.StatusForbidden, "forge identity rejected")
		return
	}
	sum := sha256.Sum256(raw)
	request := publication.Request{DeliveryID: delivery, Event: r.Header.Get("X-GitHub-Event"), PayloadDigest: hex.EncodeToString(sum[:])}
	switch r.Header.Get("X-GitHub-Event") {
	case "push":
		if event.Ref == "refs/heads/"+identity.Branch {
			request.Trigger = "push"
			request.ObservedSHA = event.After
		}
	case "pull_request":
		if event.PullRequest.Base.Ref == identity.Branch && event.Number > 0 {
			request.PRNumber = event.Number
			switch event.Action {
			case "closed":
				request.Trigger = "pr-merge"
			case "synchronize":
				request.Trigger = "pr-head"
			}
		}
	}
	if request.Trigger == "" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
		return
	}
	if request.Trigger == "pr-merge" && !event.PullRequest.Merged {
		if legacy, ok := s.Reviews.(interface {
			SignalLegacyClose(context.Context, int, string) (bool, error)
		}); ok {
			handled, err := legacy.SignalLegacyClose(r.Context(), request.PRNumber, event.PullRequest.Head.Ref)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "legacy review delivery unavailable")
				return
			}
			if handled {
				writeJSON(w, http.StatusAccepted, map[string]string{"status": "legacy-review-signaled"})
				return
			}
		}
	}
	id, err := s.Publication.RequestRelease(r.Context(), request)
	if errors.Is(err, publication.ErrUnmapped) {
		writeError(w, http.StatusNotFound, "unmapped pull request")
		return
	}
	if errors.Is(err, publication.ErrIdentity) {
		writeError(w, http.StatusForbidden, "forge identity rejected")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "release queue unavailable")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending", "operation_id": id})
}
