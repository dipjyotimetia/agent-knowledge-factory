// Package notify delivers signed release notifications to configured HTTPS
// webhooks. Promotion writes an outbox row in its own transaction
// (internal/publication); this package fans each row out to every subscriber,
// delivers it through the hardened outbound transport and records delivery
// state with retry and backoff. A notification names the workspace, the
// release SHA, the publication generation and the time. It carries no
// knowledge content and is never a source of truth: Git and the published
// pointer are.
package notify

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
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// Event is the only event type.
const Event = "release.published"

// claimBatch bounds one tick's serial deliveries so that, at requestTimeout
// each, they finish well inside claimLease. A claim that outlived its lease
// could be claimed and delivered again by another worker replica.
const (
	maxResponseBytes = 64 << 10
	claimBatch       = 8
	claimLease       = 2 * time.Minute
	fanOutWindow     = 7 * 24 * time.Hour
	retainWindow     = 30 * 24 * time.Hour
	requestTimeout   = 10 * time.Second
	// recordTimeout bounds the detached write of a delivery outcome.
	recordTimeout = 5 * time.Second
)

// Payload is the JSON body of a notification.
type Payload struct {
	Event          string    `json:"event"`
	NotificationID string    `json:"notification_id"`
	WorkspaceID    string    `json:"workspace_id"`
	ReleaseSHA     string    `json:"release_sha"`
	Generation     int64     `json:"generation"`
	PublishedAt    time.Time `json:"published_at"`
	// Withheld counts the merged files this release does not serve because
	// their change has no valid evidence. Above zero, an operator should look
	// at kfactory publication status.
	Withheld int `json:"withheld"`
}

// Subscriber is one webhook. The secret is resolved from its env reference at
// startup and never logged or stored.
type Subscriber struct {
	Name   string
	URL    *url.URL
	secret []byte
}

// Deliverer runs the delivery loop for one workspace.
type Deliverer struct {
	DB          *postgres.DB
	Workspace   string
	Subscribers []Subscriber
	MaxAttempts int
	Interval    time.Duration
	Log         *slog.Logger
	Now         func() time.Time

	client *http.Client
	vet    func(*url.URL) (*url.URL, error)
}

// New builds a deliverer from configuration. Each secret reference must
// resolve to a non-empty value. The outbound transport allows only the hosts
// of the configured URLs, https, no redirects, no private, loopback or
// metadata addresses, a 10s timeout and a capped response.
func New(db *postgres.DB, workspace string, cfg config.Notifications, lookup func(string) string) (*Deliverer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("notifications: %w", err)
	}
	interval, attempts, err := cfg.Settings()
	if err != nil {
		return nil, fmt.Errorf("notifications: %w", err)
	}
	subs := make([]Subscriber, 0, len(cfg.Webhooks))
	for _, hook := range cfg.Webhooks {
		u, err := url.Parse(hook.URL)
		if err != nil {
			return nil, fmt.Errorf("notifications.webhooks[%s].url is invalid", hook.Name)
		}
		secret, err := secretref.Resolve(hook.Secret, lookup, config.NotifySecretSchemes()...)
		if err != nil {
			return nil, fmt.Errorf("notifications.webhooks[%s].secret: %w", hook.Name, err)
		}
		subs = append(subs, Subscriber{Name: hook.Name, URL: u, secret: []byte(secret.Reveal())})
	}
	return newDeliverer(db, workspace, subs, attempts, interval, false), nil
}

func newDeliverer(db *postgres.DB, workspace string, subs []Subscriber, attempts int, interval time.Duration, allowLoopback bool) *Deliverer {
	hosts := make([]string, 0, len(subs))
	for _, s := range subs {
		hosts = append(hosts, s.URL.Host)
	}
	transport := safehttp.New(safehttp.Policy{Hosts: hosts, AllowLoopback: allowLoopback, MaxBytes: maxResponseBytes, Timeout: requestTimeout})
	client := transport.HTTPClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Deliverer{DB: db, Workspace: workspace, Subscribers: subs, MaxAttempts: attempts, Interval: interval,
		Log: slog.Default(), Now: time.Now, client: client, vet: transport.Vet}
}

// Sign returns the X-AKF-Signature-256 value: "sha256=" and the hex
// HMAC-SHA256 of timestamp + "." + body.
func Sign(secret []byte, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	// cannot fail: hash.Hash.Write never returns an error.
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte{'.'})
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Run delivers until ctx ends. Errors are logged without URLs or secrets.
func (d *Deliverer) Run(ctx context.Context) {
	ticker := time.NewTicker(d.Interval)
	defer ticker.Stop()
	for {
		if _, err := d.Tick(ctx); err != nil && ctx.Err() == nil {
			// Tick errors come from the database or ctx only: delivery
			// failures are reduced to fixed reasons, so no webhook URL,
			// header or secret reaches err.
			d.Log.Warn("release notifications", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type claimed struct {
	id, subscriber string
	attempts       int
	payload        Payload
}

// Tick fans new outbox rows out to every subscriber, delivers the due ones
// and prunes old rows. It returns how many deliveries it attempted.
func (d *Deliverer) Tick(ctx context.Context) (int, error) {
	names := make([]string, 0, len(d.Subscribers))
	byName := map[string]Subscriber{}
	for _, s := range d.Subscribers {
		names = append(names, s.Name)
		byName[s.Name] = s
	}
	var due []claimed
	err := d.DB.WithWorkspace(ctx, d.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO release_notification_deliveries(workspace_id,notification_id,subscriber)
            SELECT n.workspace_id,n.id,s.name FROM release_notifications n CROSS JOIN unnest($2::text[]) AS s(name)
            WHERE n.workspace_id=$1 AND n.published_at > now() - make_interval(secs => $3)
            ON CONFLICT DO NOTHING`, d.Workspace, names, fanOutWindow.Seconds()); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE release_notification_deliveries d
            SET next_attempt_at=now() + make_interval(secs => $3), attempts=d.attempts+1
            FROM release_notifications n
            WHERE d.workspace_id=$1 AND n.workspace_id=d.workspace_id AND n.id=d.notification_id
              AND (d.notification_id, d.subscriber) IN (
                SELECT notification_id, subscriber FROM release_notification_deliveries
                WHERE workspace_id=$1 AND state='pending' AND next_attempt_at<=now() AND subscriber=ANY($2::text[])
                ORDER BY next_attempt_at LIMIT $4 FOR UPDATE SKIP LOCKED)
            RETURNING d.notification_id::text, d.subscriber, d.attempts, n.git_sha, n.generation, n.published_at, n.withheld`,
			d.Workspace, names, claimLease.Seconds(), claimBatch)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c := claimed{payload: Payload{Event: Event, WorkspaceID: d.Workspace}}
			if err := rows.Scan(&c.id, &c.subscriber, &c.attempts, &c.payload.ReleaseSHA, &c.payload.Generation, &c.payload.PublishedAt, &c.payload.Withheld); err != nil {
				return err
			}
			c.payload.NotificationID = c.id
			c.payload.PublishedAt = c.payload.PublishedAt.UTC()
			due = append(due, c)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM release_notifications WHERE workspace_id=$1 AND published_at < now() - make_interval(secs => $2)`, d.Workspace, retainWindow.Seconds())
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("claim notification deliveries: %w", err)
	}
	// One failed record does not abandon the rest of the batch: those would
	// otherwise wait out the claim lease unsent.
	var errs []error
	for _, c := range due {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		status, reason := d.deliver(ctx, byName[c.subscriber], c.payload)
		// The POST already happened: record its outcome even if ctx was
		// cancelled meanwhile, so a delivered webhook is not sent again
		// after the claim lease expires.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
		err := d.record(rctx, c, status, reason)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("record notification delivery: %w", err))
		}
	}
	return len(due), errors.Join(errs...)
}

// deliver sends one signed POST. It returns the HTTP status (0 when none) and
// a short reason that never contains the URL, a header or the body.
func (d *Deliverer) deliver(ctx context.Context, sub Subscriber, payload Payload) (int, string) {
	if sub.URL == nil {
		return 0, "unknown_subscriber"
	}
	target, err := d.vet(sub.URL)
	if err != nil {
		return 0, "refused"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, "encode"
	}
	ts := strconv.FormatInt(d.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return 0, "request"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "akf-release-notifier/1")
	req.Header.Set("X-AKF-Event", Event)
	req.Header.Set("X-AKF-Delivery", payload.NotificationID)
	req.Header.Set("X-AKF-Timestamp", ts)
	req.Header.Set("X-AKF-Signature-256", Sign(sub.secret, ts, body))
	resp, err := d.client.Do(req)
	if err != nil {
		var netErr net.Error
		switch {
		case errors.Is(err, safehttp.ErrNotAllowed):
			return 0, "refused"
		case errors.As(err, &netErr) && netErr.Timeout():
			return 0, "timeout"
		default:
			return 0, "transport"
		}
	}
	// Draining and closing are best effort: the status is already known, and
	// a failure only costs the connection's reuse.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, ""
	}
	return resp.StatusCode, "status"
}

// record writes one delivery's outcome. The metric counts only outcomes that
// were written.
func (d *Deliverer) record(ctx context.Context, c claimed, status int, reason string) error {
	var outcome string
	err := d.DB.WithWorkspace(ctx, d.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		switch {
		case reason == "":
			outcome = "delivered"
			_, err = tx.Exec(ctx, `UPDATE release_notification_deliveries SET state='delivered',delivered_at=now(),last_status=$4,last_error=''
                WHERE workspace_id=$1 AND notification_id=$2 AND subscriber=$3`, d.Workspace, c.id, c.subscriber, status)
		case c.attempts >= d.MaxAttempts:
			outcome = "failed"
			_, err = tx.Exec(ctx, `UPDATE release_notification_deliveries SET state='failed',last_status=$4,last_error=$5
                WHERE workspace_id=$1 AND notification_id=$2 AND subscriber=$3`, d.Workspace, c.id, c.subscriber, status, reason)
		default:
			outcome = "retry"
			_, err = tx.Exec(ctx, `UPDATE release_notification_deliveries SET next_attempt_at=now() + make_interval(secs => $6),
                last_status=$4,last_error=$5 WHERE workspace_id=$1 AND notification_id=$2 AND subscriber=$3`,
				d.Workspace, c.id, c.subscriber, status, reason, backoff(c.attempts).Seconds())
		}
		return err
	})
	if err != nil {
		return err
	}
	telemetry.NotificationDeliveries.Inc(outcome)
	return nil
}

// backoff is the wait after the given number of failed attempts: 30s doubling
// to at most 1h.
func backoff(attempts int) time.Duration {
	wait := 30 * time.Second
	for i := 1; i < attempts && wait < time.Hour; i++ {
		wait *= 2
	}
	return min(wait, time.Hour)
}
