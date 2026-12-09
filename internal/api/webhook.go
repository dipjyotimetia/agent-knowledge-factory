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
	"net/netip"
	"slices"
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

func (s *Server) githubWebhook(w http.ResponseWriter, r *http.Request, admit admitFunc) {
	// Without a secret no signature can verify: refuse before reading a body.
	if s.WebhookSecret == "" {
		writeError(w, http.StatusUnauthorized, "signature rejected")
		return
	}
	body, ok := readWebhookBody(w, r, 1<<20)
	if !ok {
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
	// The route-wide slot is taken only for a verified delivery, around the
	// database work: unauthenticated or slow senders cannot hold it.
	release, ok := admit(w)
	if !ok {
		return
	}
	defer release()
	s.enqueueWebhook(w, r, delivery, body)
}

// readWebhookBody reads at most limit bytes. An oversized body answers 413
// payload_too_large, any other read failure 400.
func readWebhookBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		writeCoded(w, http.StatusRequestEntityTooLarge, "payload_too_large", "webhook body is too large")
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "body unreadable")
		return nil, false
	}
	return body, true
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
	// webhookInFlight bounds the route's database work. A handler takes it
	// through admitFunc only after the cheap checks that need no database.
	webhookInFlight = 8
	// webhookPeerInFlight bounds one peer's requests in flight on the source
	// route, body read included, so a few slow senders cannot hold every
	// route-wide slot's worth of connections.
	webhookPeerInFlight = 4
	// githubPeerInFlight is the same bound on the GitHub route. Deliveries
	// burst from a few GitHub addresses, so it is generous; it still caps
	// the 1 MiB bodies one address can hold open at once.
	githubPeerInFlight = 32
)

// admitFunc takes one of the route's webhookInFlight slots, or answers 429
// with Retry-After and reports false.
type admitFunc func(w http.ResponseWriter) (release func(), ok bool)

// throttleWebhook refuses with 429 and Retry-After, never queues, before the
// body is read: webhookPerMinute requests a minute per peer address and, when
// peerInFlight > 0, that many in flight per peer. The route-wide in-flight
// bound is left to the handler (admit), which takes it around database work.
func (s *Server) throttleWebhook(route string, peerInFlight int, next func(http.ResponseWriter, *http.Request, admitFunc)) http.Handler {
	perPeer := ratelimit.NewLimiter(webhookPerMinute, s.now)
	var peers *ratelimit.Gate
	if peerInFlight > 0 {
		peers = ratelimit.NewGate(peerInFlight)
	}
	inflight := ratelimit.NewGate(webhookInFlight)
	admit := func(w http.ResponseWriter) (func(), bool) {
		release, ok := inflight.Acquire(route)
		if !ok {
			w.Header().Set("Retry-After", "1")
			writeCoded(w, http.StatusTooManyRequests, "too_many_requests", "too many webhook deliveries in flight")
		}
		return release, ok
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := s.webhookPeer(r)
		if wait, ok := perPeer.Allow(peer); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
			writeCoded(w, http.StatusTooManyRequests, "rate_limited", "too many webhook deliveries from this address")
			return
		}
		if peers != nil {
			release, ok := peers.Acquire(peer)
			if !ok {
				w.Header().Set("Retry-After", "1")
				writeCoded(w, http.StatusTooManyRequests, "too_many_requests", "too many webhook deliveries in flight from this address")
				return
			}
			defer release()
		}
		next(w, r, admit)
	})
}

// SetTrustedProxies names the reverse proxies whose X-Forwarded-For the
// webhook throttle believes (mcp.http.tls.trusted_proxies). Without it every
// sender behind the proxy would share the proxy's bucket. Call it before
// Handler.
func (s *Server) SetTrustedProxies(prefixes []netip.Prefix) {
	s.trustedProxies = prefixes
}

func (s *Server) trustedProxy(addr netip.Addr) bool {
	for _, prefix := range s.trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// webhookPeer is the throttle key of a webhook sender. It is the connection's
// address unless that address is a trusted proxy: then it is the nearest
// X-Forwarded-For entry, read from the right, that is not itself a trusted
// proxy. Entries further left are the client's own claim and are ignored. An
// IPv6 sender is keyed by its /64, which one host usually controls whole.
func (s *Server) webhookPeer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	if s.trustedProxy(addr) {
		var hops []string
		for _, v := range r.Header.Values("X-Forwarded-For") {
			hops = append(hops, strings.Split(v, ",")...)
		}
		for _, raw := range slices.Backward(hops) {
			hop, err := netip.ParseAddr(strings.TrimSpace(raw))
			if err != nil {
				break // an unparsable hop ends what can be believed
			}
			addr = hop.Unmap()
			if !s.trustedProxy(addr) {
				break
			}
		}
	}
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}
