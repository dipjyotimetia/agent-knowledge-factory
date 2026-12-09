package sources

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const webhookSkew = 5 * time.Minute

var sourceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// Webhook errors. Text is safe to return.
var (
	// ErrWebhookRejected means the signature, timestamp or source secret failed.
	ErrWebhookRejected = errors.New("source webhook rejected")
	// ErrWebhookInvalid means the signed body is not a usable event.
	ErrWebhookInvalid = errors.New("source webhook invalid")
)

// WebhookResult is the outcome of one accepted delivery. It holds no body
// and no secret.
type WebhookResult struct {
	// Status is "accepted" or "duplicate".
	Status string
	ID     string
}

// WebhookIngest verifies a per-source HMAC and enqueues one sync. Lookup
// resolves the secret reference. It is never stored.
type WebhookIngest struct {
	DB interface {
		WithWorkspace(ctx context.Context, workspaceID string, fn func(ctx context.Context, tx pgx.Tx) error) error
	}
	Lookup func(string) string
	Now    func() time.Time
}

func (w WebhookIngest) now() time.Time { return ingestion.UTCNow(w.Now) }

// SignEvent is the X-AKF-Signature-256 value for timestamp and body.
// The signed input is timestamp + "." + body, so a captured body cannot be
// replayed under a fresh timestamp without the secret.
func SignEvent(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	// cannot fail: hash.Hash.Write never returns an error.
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte{'.'})
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Accept checks the signature and timestamp, records the payload digest once,
// and enqueues a sync of that source. A repeated digest is a duplicate and
// does not enqueue again.
func (w WebhookIngest) Accept(ctx context.Context, workspace, sourceID, timestamp, signature string, body []byte) (WebhookResult, error) {
	if err := domain.ValidateWorkspaceID(workspace); err != nil || !sourceIDPattern.MatchString(sourceID) {
		return WebhookResult{}, ErrWebhookRejected
	}
	when, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return WebhookResult{}, ErrWebhookRejected
	}
	at := time.Unix(when, 0).UTC()
	now := w.now()
	if at.Before(now.Add(-webhookSkew)) || at.After(now.Add(time.Minute)) {
		return WebhookResult{}, ErrWebhookRejected
	}
	var secretRef string
	var rawScope []byte
	err = w.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT webhook_secret_ref, scope FROM source_connections
			WHERE workspace_id=$1 AND source_id=$2 AND retired_at IS NULL`, workspace, sourceID).Scan(&secretRef, &rawScope)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWebhookRejected
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrWebhookRejected) {
			return WebhookResult{}, err
		}
		return WebhookResult{}, fmt.Errorf("source webhook store: %w", err)
	}
	secret, err := Credential(secretRef, w.Lookup)
	if err != nil || secret == "" || !hmac.Equal([]byte(SignEvent(secret, timestamp, body)), []byte(signature)) {
		return WebhookResult{}, ErrWebhookRejected
	}
	event, err := decodeWebhook(body)
	if err != nil {
		return WebhookResult{}, err
	}
	var scope Scope
	if len(rawScope) > 0 {
		if err := json.Unmarshal(rawScope, &scope); err != nil {
			return WebhookResult{}, ErrWebhookInvalid
		}
	}
	if err := eventInScope(scope, event); err != nil {
		return WebhookResult{}, err
	}
	// The digest covers the signed timestamp as well as the body, so a
	// legitimately repeated event (same body, fresh timestamp) is a new sync
	// request while a replay of the same signed delivery stays a duplicate.
	sum := sha256.Sum256(append([]byte(timestamp+"."), body...))
	digest := hex.EncodeToString(sum[:])
	var result WebhookResult
	err = w.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO source_webhook_receipts(workspace_id,source_id,payload_digest)
			VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, workspace, sourceID, digest)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			result.Status = "duplicate"
			return nil
		}
		id := uuid.NewString()
		if _, err := tx.Exec(ctx, `INSERT INTO source_sync_requests(workspace_id,id,source_id,payload_digest,locations,kind)
			VALUES($1,$2,$3,$4,$5,$6)`, workspace, id, sourceID, digest, event.Locations, event.Kind); err != nil {
			return err
		}
		result.Status, result.ID = "accepted", id
		return nil
	})
	if err != nil {
		return WebhookResult{}, fmt.Errorf("source webhook store: %w", err)
	}
	return result, nil
}

type webhookBody struct {
	Kind      string   `json:"kind"`
	Locations []string `json:"locations"`
}

func decodeWebhook(body []byte) (webhookBody, error) {
	if len(body) == 0 || len(body) > 64<<10 {
		return webhookBody{}, ErrWebhookInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var event webhookBody
	if err := dec.Decode(&event); err != nil {
		return webhookBody{}, ErrWebhookInvalid
	}
	// Exactly one JSON value: anything after it, even a stray '}' or ']'
	// that More would not report, is refused.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return webhookBody{}, ErrWebhookInvalid
	}
	if event.Kind == "" {
		event.Kind = "upsert"
	}
	switch event.Kind {
	case "upsert", "delete", "permission-change":
	default:
		return webhookBody{}, ErrWebhookInvalid
	}
	if len(event.Locations) > 20 {
		return webhookBody{}, ErrWebhookInvalid
	}
	if event.Locations == nil {
		event.Locations = []string{}
	}
	return event, nil
}

func eventInScope(scope Scope, event webhookBody) error {
	for _, location := range event.Locations {
		if !locationInScope(scope, location) {
			return ErrWebhookInvalid
		}
	}
	return nil
}

func locationInScope(scope Scope, location string) bool {
	if location == "" || len(location) > 1000 || strings.Contains(location, "..") || strings.ContainsAny(location, "\\ \n\r\t") {
		return false
	}
	if scope.Channel != "" {
		return strings.HasPrefix(location, "slack://"+scope.Channel+"/")
	}
	if len(scope.AllowPaths) > 0 {
		path := location
		if _, rest, ok := strings.Cut(location, "://"); ok {
			parts := strings.SplitN(rest, "/", 3)
			if len(parts) == 3 {
				path = parts[2]
			}
		}
		ok := false
		for _, prefix := range scope.AllowPaths {
			if github.PathUnder(path, prefix) {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	if len(scope.Roots) > 0 && !(akfsource.Allowlist{Roots: scope.Roots}).AllowsRoot(location) {
		return false
	}
	return true
}
