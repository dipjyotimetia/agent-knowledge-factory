package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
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
	Signal(ctx context.Context, gapID string, signal domain.ReviewSignal) error
}

func (s *Server) githubWebhook(w http.ResponseWriter, r *http.Request) {
	// Without a secret no signature can verify: refuse before reading a body.
	if s.WebhookSecret == "" {
		writeError(w, http.StatusUnauthorized, "signature rejected")
		return
	}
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
		s.logError(r, "github webhook enqueue", err)
		writeError(w, http.StatusServiceUnavailable, "release queue unavailable")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending", "operation_id": id})
}

// Bounds of an unauthenticated webhook route. Neither route has a principal to
// charge, so each is bounded per peer address and in total: a caller looping
// on a route cannot pin the database pool that /v1 and MCP share.
const (
	webhookPerMinute = 300
	webhookInFlight  = 8
)

// throttleWebhook refuses with 429 and Retry-After, never queues, before the
// body is read: webhookPerMinute requests a minute per peer address, and
// webhookInFlight requests in flight on the route.
func (s *Server) throttleWebhook(route string, next http.Handler) http.Handler {
	perPeer := ratelimit.NewLimiter(webhookPerMinute, s.now)
	inflight := ratelimit.NewGate(webhookInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := r.RemoteAddr
		if host, _, err := net.SplitHostPort(peer); err == nil {
			peer = host
		}
		if wait, ok := perPeer.Allow(peer); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
			writeCoded(w, http.StatusTooManyRequests, "rate_limited", "too many webhook deliveries from this address")
			return
		}
		release, ok := inflight.Acquire(route)
		if !ok {
			w.Header().Set("Retry-After", "1")
			writeCoded(w, http.StatusTooManyRequests, "too_many_requests", "too many webhook deliveries in flight")
			return
		}
		defer release()
		next.ServeHTTP(w, r)
	})
}
