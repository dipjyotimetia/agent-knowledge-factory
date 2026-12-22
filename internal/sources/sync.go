package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Sync outcomes. The values are stored in source_sync_runs, audit details,
// metric labels and workflow results, so they never change.
const (
	OutcomeComplete = "complete"
	OutcomePartial  = "partial"
	OutcomeFailed   = "failed"
	OutcomeSkipped  = "skipped"
	OutcomeRevoked  = "revoked"
)

// Stable sync result codes, stored like the outcomes.
const (
	codeInternal            = "internal"
	codeNotShareable        = "not-shareable"
	codeAuthUnavailable     = "credential-unavailable"
	codeConnectorConfig     = "connector-config"
	codeProviderDenied      = "provider-denied"
	codeOperatorRevoked     = "operator-revoked"
	codeAttestationExpired  = "attestation-expired"
	codePermissionUnknown   = "permission-unknown"
	codePageLimit           = "page-limit"
	codeBudgetExhausted     = "budget-exhausted"
	codeRateLimited         = "rate-limited"
	codeUnauthorized        = "unauthorized"
	codeNotAllowlisted      = "not-allowlisted"
	codeContentRejected     = "content-rejected"
	codeCheckpointMoved     = "checkpoint-moved"
	codeCanceled            = "canceled"
	codeNotFound            = "not-found"
	codeProviderUnavailable = "provider-unavailable"
)

// Result is what one source sync did. It carries counts and stable codes only.
type Result struct {
	SourceID string `json:"source_id"`
	// Outcome is complete, partial, failed, skipped or revoked.
	Outcome    string `json:"outcome"`
	Code       string `json:"code"`
	Flag       string `json:"flag"`
	Pages      int    `json:"pages"`
	Changes    int    `json:"changes"`
	Snapshots  int    `json:"snapshots"`
	Rejected   int    `json:"rejected"`
	Skipped    int    `json:"skipped"`
	Tombstones int    `json:"tombstones"`
	Requests   int    `json:"requests"`
	Complete   bool   `json:"complete"`
}

// Syncer pulls changes from the configured sources into the registry. One
// run is bounded in pages, changes and HTTP requests, and a checkpoint moves
// only in the transaction that stored the page it covers.
type Syncer struct {
	Store
	Sources []config.Source
	Lookup  func(string) string
	// AllowLoopback permits http to loopback fixtures. Dev and tests only.
	AllowLoopback bool
	Sleep         func(context.Context, time.Duration) error
	Factory       Factory
	// MaxPages bounds one run. Zero means 25.
	MaxPages int
	// BeforeCheckpoint is a test seam called inside the page transaction after
	// every write and before the checkpoint moves. An error rolls the page back.
	BeforeCheckpoint func(sourceID string, page int) error
}

func (s *Syncer) factory() Factory {
	if s.Factory != nil {
		return s.Factory
	}
	return NewConnector
}

func (s *Syncer) source(id string) (config.Source, bool) {
	for _, src := range s.Sources {
		if src.ID == id {
			return src, true
		}
	}
	return config.Source{}, false
}

// SourceIDs lists the configured source ids in a stable order.
func (s *Syncer) SourceIDs() []string {
	var ids []string
	for _, src := range s.Sources {
		ids = append(ids, src.ID)
	}
	slices.Sort(ids)
	return ids
}

// runBudget reserves one request in the durable run row before the request is
// made. The reservation commits on its own, so a crash after it still counts.
type runBudget struct {
	s     *Syncer
	runID string
	used  int
}

func (b *runBudget) Reserve(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var ok bool
	err := b.s.DB.WithWorkspace(ctx, b.s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE source_sync_runs SET requests_used=requests_used+1 WHERE workspace_id=$1 AND id=$2 AND requests_used<request_limit`,
			b.s.Workspace, b.runID)
		ok = err == nil && tag.RowsAffected() == 1
		return err
	})
	if err != nil {
		return err
	}
	if !ok {
		return ingestion.ErrBudgetExhausted
	}
	b.used++
	return nil
}

// SyncAll reconciles the registry and syncs every configured source that is
// due. A failure of one source never stops another and never moves another's
// checkpoint. force ignores each source's poll interval.
func (s *Syncer) SyncAll(ctx context.Context, trigger string, force bool) ([]Result, error) {
	if _, err := s.Reconcile(ctx, s.Sources); err != nil {
		return nil, fmt.Errorf("reconcile sources: %w", err)
	}
	var out []Result
	for _, id := range s.SourceIDs() {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !force {
			due, err := s.due(ctx, id)
			if err != nil {
				return out, err
			}
			if !due {
				continue
			}
		}
		res, err := s.SyncSource(ctx, id, trigger)
		if err != nil && ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err != nil {
			res.SourceID, res.Outcome = id, OutcomeFailed
			if res.Code == "" {
				res.Code = codeInternal
			}
		}
		out = append(out, res)
	}
	return out, nil
}

// Due reports whether a source's poll interval has elapsed since its last scan.
func (s *Syncer) Due(ctx context.Context, id string) (bool, error) { return s.due(ctx, id) }

func (s *Syncer) due(ctx context.Context, id string) (bool, error) {
	src, ok := s.source(id)
	if !ok {
		return false, nil
	}
	var last *time.Time
	var pending bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT last_scan_at FROM source_checkpoints WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, id).Scan(&last)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_sync_requests WHERE workspace_id=$1 AND source_id=$2 AND state='pending')`, s.Workspace, id).Scan(&pending)
	})
	if err != nil {
		return false, err
	}
	if pending {
		return true, nil
	}
	return last == nil || s.now().Sub(*last) >= src.Poll(), nil
}

func (s *Syncer) probe(src config.Source) ingestion.SourceRef {
	return ingestion.SourceRef{SourceID: src.ID, Location: probeLocation(src)}
}

type checkpoint struct {
	cursor   string
	scanning bool
	batch    string
	full     bool
	flag     string
	head     string
}

func (s *Syncer) loadCheckpoint(ctx context.Context, tx pgx.Tx, id string, lock bool) (checkpoint, error) {
	q := `SELECT cursor, scanning, coalesce(scan_batch_id::text,''), full_scan, flag, head FROM source_checkpoints WHERE workspace_id=$1 AND source_id=$2`
	if lock {
		q += " FOR UPDATE"
	}
	var cp checkpoint
	err := tx.QueryRow(ctx, q, s.Workspace, id).Scan(&cp.cursor, &cp.scanning, &cp.batch, &cp.full, &cp.flag, &cp.head)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `INSERT INTO source_checkpoints(workspace_id,source_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, s.Workspace, id); err != nil {
			return cp, err
		}
		return s.loadCheckpoint(ctx, tx, id, lock)
	}
	return cp, err
}

// SyncSource runs one bounded sync of one source and records its outcome in
// the source sync metrics.
func (s *Syncer) SyncSource(ctx context.Context, sourceID, trigger string) (Result, error) {
	res, err := s.syncSource(ctx, sourceID, trigger)
	if errors.Is(err, ErrUnknownSource) {
		return res, err
	}
	recorded := res
	if err != nil && recorded.Outcome == "" {
		recorded.Outcome, recorded.Code = OutcomeFailed, codeInternal
	}
	s.recordSync(ctx, sourceID, recorded)
	return res, err
}

func (s *Syncer) syncSource(ctx context.Context, sourceID, trigger string) (Result, error) {
	res := Result{SourceID: sourceID}
	src, ok := s.source(sourceID)
	if !ok {
		return res, ErrUnknownSource
	}
	conns, err := s.Connections(ctx)
	if err != nil {
		return res, err
	}
	var conn Connection
	for _, c := range conns {
		if c.SourceID == sourceID {
			conn = c
		}
	}
	if conn.SourceID == "" {
		return res, ErrUnknownSource
	}
	if !src.WorkspaceShareable {
		res.Outcome, res.Code = OutcomeSkipped, codeNotShareable
		if err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE source_sync_requests SET state='done' WHERE workspace_id=$1 AND source_id=$2 AND state='pending'`, s.Workspace, sourceID)
			return err
		}); err != nil {
			return res, fmt.Errorf("close sync requests: %w", err)
		}
		return res, nil
	}
	runID := uuid.NewString()
	if err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO source_sync_runs(workspace_id,id,source_id,trigger,request_limit) VALUES($1,$2,$3,$4,$5)`,
			s.Workspace, runID, sourceID, trigger, src.RequestLimit())
		return err
	}); err != nil {
		return res, fmt.Errorf("start sync run: %w", err)
	}
	// Only requests that existed before the scan began are covered by it. One
	// that arrives mid-run stays pending for the next run.
	covered, err := s.pendingRequests(ctx, sourceID)
	if err != nil {
		res.Outcome, res.Code = OutcomeFailed, codeInternal
		logSyncError(ctx, sourceID, "load pending sync requests", res.Code, err)
		s.finishRunBestEffort(ctx, runID, sourceID, nil, &res)
		return res, nil
	}
	budget := &runBudget{s: s, runID: runID}
	finished := false
	defer func() {
		if !finished {
			res.Requests = budget.used
			s.finishRunBestEffort(ctx, runID, sourceID, covered, &res)
		}
	}()
	// A configured credential that is malformed, unset or empty fails the run
	// here. The provider is never called without the credential it expects.
	token, err := Credential(src.CredentialRef, s.Lookup)
	if err != nil {
		res.Outcome, res.Code = OutcomeFailed, codeAuthUnavailable
		return res, nil
	}
	connector, err := s.factory()(src, FactoryOptions{Token: token, Budget: budget,
		AllowLoopback: s.AllowLoopback, Sleep: s.Sleep, Now: s.Now})
	if err != nil {
		res.Outcome, res.Code = OutcomeFailed, codeConnectorConfig
		return res, nil
	}
	if stop := s.checkPermission(ctx, src, conn, connector, &res); stop {
		res.Requests = budget.used
		finished = true
		return res, s.finishRunDetached(ctx, runID, sourceID, covered, &res)
	}
	s.scan(ctx, src, conn, connector, &res)
	res.Requests = budget.used
	finished = true
	return res, s.finishRunDetached(ctx, runID, sourceID, covered, &res)
}

// finishRunDetached closes a run on the normal exit path. Like
// finishRunBestEffort it ignores cancellation of ctx, so a run whose caller
// was cancelled mid-scan is still closed and audited, but it returns the
// error to the caller.
func (s *Syncer) finishRunDetached(ctx context.Context, runID, sourceID string, covered []string, res *Result) error {
	dctx, cancel := detached(ctx)
	defer cancel()
	return s.finishRun(dctx, runID, sourceID, covered, res)
}

// errStore marks a failure of this service's own database during a scan, so
// failureCode reports it as internal and not as a provider outage.
var errStore = errors.New("source store")

// failureCode maps an error to a stable, content-free code. Provider text,
// URLs and tokens never reach a stored row or a workflow result.
func failureCode(err error) string {
	var rl *safehttp.RateLimitError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ingestion.ErrBudgetExhausted):
		return codeBudgetExhausted
	case errors.As(err, &rl), errors.Is(err, ingestion.ErrRateLimited):
		return codeRateLimited
	case errors.Is(err, ingestion.ErrUnauthorized):
		return codeUnauthorized
	case errors.Is(err, ingestion.ErrNotAllowlisted), errors.Is(err, safehttp.ErrNotAllowed):
		return codeNotAllowlisted
	case errors.Is(err, ingestion.ErrContentRejected), errors.Is(err, safehttp.ErrTooLarge):
		return codeContentRejected
	case errors.Is(err, ErrCheckpointMoved):
		return codeCheckpointMoved
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return codeCanceled
	case errors.Is(err, ingestion.ErrNotFound):
		return codeNotFound
	case errors.Is(err, errStore):
		return codeInternal
	}
	return codeProviderUnavailable
}

// checkPermission refreshes the source's access state. It returns true when
// the sync must stop.
func (s *Syncer) checkPermission(ctx context.Context, src config.Source, conn Connection, c ingestion.SourceConnector, res *Result) bool {
	state, err := c.Permissions(ctx, s.probe(src))
	now := s.now()
	if err != nil {
		res.Outcome, res.Code = OutcomeFailed, failureCode(err)
		logSyncError(ctx, src.ID, "source permission check failed", res.Code, err)
		s.noteFailure(ctx, src.ID, res.Code, now)
		return true
	}
	switch state.Status {
	case ingestion.PermissionDenied:
		res.Outcome, res.Code = OutcomeRevoked, codeProviderDenied
		err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			// One 404 or 403 can be a transient provider answer, so the first
			// denial only stops serving. Bodies are purged when the denial
			// is observed again by a later sync.
			var state, reason string
			err := tx.QueryRow(ctx, `SELECT state, coalesce(reason_code,'') FROM source_access_state WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, src.ID).Scan(&state, &reason)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			confirmed := err == nil && state == "deny" && reason == "provider-denied"
			_, err = RevokeTx(ctx, tx, s.Workspace, RevokeRequest{SourceID: src.ID, Kind: KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: confirmed})
			return err
		})
		if err != nil {
			slog.Default().ErrorContext(ctx, "source revocation failed", "source", src.ID, "err", err)
			res.Outcome, res.Code = OutcomeFailed, codeInternal
		}
		return true
	case ingestion.PermissionGranted:
		expires := now.Add(conn.TTL)
		proof := state.Proof
		if proof != ingestion.ProofProvider {
			// Reachability is not permission. Only the operator's unexpired
			// attestation makes this source shareable.
			until, perr := src.ShareableExpiry()
			if perr != nil || until.IsZero() || !until.After(now) {
				res.Outcome, res.Code = OutcomeRevoked, codeAttestationExpired
				if err := s.revokeOnce(ctx, src.ID, KindShareabilityWithdrawn, "attestation-expired"); err != nil {
					slog.Default().ErrorContext(ctx, "source revocation failed", "source", src.ID, "err", err)
					res.Outcome, res.Code = OutcomeFailed, codeInternal
				}
				return true
			}
			proof = ingestion.ProofAttestation
			if until.Before(expires) {
				expires = until
			}
		}
		err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			return SetAllowTx(ctx, tx, s.Workspace, src.ID, string(proof), "ok", now, expires)
		})
		if errors.Is(err, ErrOperatorRevoked) {
			// The provider still grants access, but an operator withdrew the
			// source. That stands until an operator restores it.
			res.Outcome, res.Code = OutcomeRevoked, codeOperatorRevoked
			return true
		}
		if err != nil {
			res.Outcome, res.Code = OutcomeFailed, codeInternal
			logSyncError(ctx, src.ID, "record source access", res.Code, err)
			return true
		}
		return false
	}
	// Unknown: nothing was proven. The previous check, if any, keeps its own
	// expiry. No content is fetched and nothing is marked deleted.
	res.Outcome, res.Code = OutcomeFailed, codePermissionUnknown
	s.noteFailure(ctx, src.ID, res.Code, now)
	return true
}

// noteFailure records a failed check on the access state, which keeps its
// last proof and its own expiry, and on the checkpoint, which is what status
// reports.
// It is best effort: the run has already failed, so an error is logged.
func (s *Syncer) noteFailure(ctx context.Context, sourceID, code string, at time.Time) {
	dctx, cancel := detached(ctx)
	defer cancel()
	err := s.DB.WithWorkspace(dctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := NoteFailureTx(ctx, tx, s.Workspace, sourceID, code, at); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO source_checkpoints(workspace_id,source_id,last_error_code,consecutive_failures,last_scan_at,updated_at)
			VALUES($1,$2,$3,1,$4,$4) ON CONFLICT (workspace_id,source_id) DO UPDATE SET last_error_code=$3,
			consecutive_failures=source_checkpoints.consecutive_failures+1,last_scan_at=$4,updated_at=$4`, s.Workspace, sourceID, code, at)
		return err
	})
	if err != nil {
		slog.Default().ErrorContext(ctx, "record source failure", "source", sourceID, "code", code, "err", err)
	}
}

// finishRunBestEffort closes a run on a path that has no error to return.
// It ignores cancellation of ctx so the run row is still closed, within
// detachedTimeout, and logs a failure instead of dropping it.
func (s *Syncer) finishRunBestEffort(ctx context.Context, runID, sourceID string, covered []string, res *Result) {
	dctx, cancel := detached(ctx)
	defer cancel()
	if err := s.finishRun(dctx, runID, sourceID, covered, res); err != nil {
		slog.Default().ErrorContext(ctx, "finish source sync run", "source", sourceID, "run", runID, "err", err)
	}
}

// detachedTimeout bounds a cleanup write that must outlive the caller's
// cancellation, so a stalled database cannot hold the activity or the CLI.
const detachedTimeout = 10 * time.Second

// detached keeps ctx's values but not its cancellation or deadline, and
// applies detachedTimeout instead.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), detachedTimeout)
}

// logSyncError logs why a sync stopped. The stored result keeps only the
// stable code; the error is for the operator. Connector errors carry no URL,
// token or content (safehttp strips them) and store errors carry no content,
// so only the error value is logged, never a snapshot or request body.
func logSyncError(ctx context.Context, sourceID, msg, code string, err error) {
	slog.Default().WarnContext(ctx, msg, "source", sourceID, "code", code, "err", err)
}

// revokeOnce revokes a source unless it is already denied. A failure to read
// the access state or to revoke is returned, never treated as "already denied".
func (s *Syncer) revokeOnce(ctx context.Context, sourceID, kind, reason string) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var state string
		err := tx.QueryRow(ctx, `SELECT state FROM source_access_state WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, sourceID).Scan(&state)
		switch {
		case err == nil && state == "deny":
			return nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read access state: %w", err)
		}
		_, err = RevokeTx(ctx, tx, s.Workspace, RevokeRequest{SourceID: sourceID, Kind: kind, Reason: reason, Actor: "source-sync", Purge: true})
		return err
	})
}

type known struct {
	state     string
	version   string
	contentID string
	digest    string
	// emptied is true when the stored snapshot body was emptied by retention
	// (not purged by a revocation) and so can be restored by a refetch.
	emptied bool
}

type prepared struct {
	change    ingestion.Change
	snap      *ingestion.Snapshot
	skip      string
	reject    string
	contentID string
}

func (s *Syncer) scan(ctx context.Context, src config.Source, conn Connection, c ingestion.SourceConnector, res *Result) {
	var cp checkpoint
	if err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if cp, err = s.loadCheckpoint(ctx, tx, src.ID, true); err != nil {
			return err
		}
		if !cp.scanning {
			cp.batch, cp.scanning, cp.full, cp.flag = uuid.NewString(), true, false, ""
			_, err = tx.Exec(ctx, `UPDATE source_checkpoints SET scanning=true, scan_batch_id=$3, full_scan=false, flag='', updated_at=clock_timestamp()
				WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, src.ID, cp.batch)
		}
		return err
	}); err != nil {
		res.Outcome, res.Code = OutcomeFailed, codeInternal
		logSyncError(ctx, src.ID, "load source checkpoint", res.Code, err)
		return
	}
	scope := ingestion.Scope{SourceID: src.ID, Roots: src.Paths}
	maxPages := s.MaxPages
	if maxPages <= 0 {
		maxPages = 25
	}
	cursor := ingestion.Cursor(cp.cursor)
	for res.Pages < maxPages {
		page, err := c.Discover(ctx, scope, cursor, akfsource.ClampPage(src.ChangeLimit(), config.SourceDefaultMaxChanges, config.SourceHardMaxChanges))
		if err != nil {
			s.fail(ctx, src.ID, res, err)
			return
		}
		items, err := s.prepare(ctx, src, conn, c, page)
		if err != nil {
			s.fail(ctx, src.ID, res, err)
			return
		}
		applied, err := s.apply(ctx, src, conn, cp, cursor, page, items, res.Pages+1)
		if err != nil {
			s.fail(ctx, src.ID, res, err)
			return
		}
		res.Pages++
		res.Changes += applied.changes
		res.Snapshots += applied.snapshots
		res.Rejected += applied.rejected
		res.Skipped += applied.skipped
		res.Tombstones += applied.tombstones
		if page.Flag != "" {
			res.Flag = page.Flag
		}
		cp.full = cp.full || page.Full
		cp.flag = firstNonEmpty(page.Flag, cp.flag)
		cursor = page.Next
		if !page.More {
			res.Outcome, res.Complete = OutcomeComplete, true
			return
		}
		if res.Changes >= src.ChangeLimit() {
			break
		}
	}
	res.Outcome, res.Code = OutcomePartial, codePageLimit
}

func (s *Syncer) fail(ctx context.Context, id string, res *Result, err error) {
	res.Code = failureCode(err)
	res.Outcome = OutcomeFailed
	if res.Code == codeRateLimited || res.Code == codeBudgetExhausted || res.Pages > 0 {
		res.Outcome = OutcomePartial
	}
	logSyncError(ctx, id, "source sync failed", res.Code, err)
	s.noteFailure(ctx, id, res.Code, s.now())
}

// prepare fetches the versions a page needs. It runs outside any transaction.
// A transient error aborts the page so nothing is skipped. A version that
// moved or vanished is left for the next scan to rediscover.
func (s *Syncer) prepare(ctx context.Context, src config.Source, conn Connection, c ingestion.SourceConnector, page ingestion.ChangePage) ([]prepared, error) {
	locations := make([]string, 0, len(page.Changes))
	for _, ch := range page.Changes {
		locations = append(locations, ch.Location)
	}
	objs, snaps, err := s.lookup(ctx, src.ID, conn.ID, locations)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errStore, err)
	}
	out := make([]prepared, 0, len(page.Changes))
	for _, ch := range page.Changes {
		ch.SourceID = src.ID
		if !ch.Kind.Valid() || ch.Location == "" || ch.Version == "" {
			return nil, ingestion.ErrNotAllowlisted
		}
		p := prepared{change: ch, contentID: firstNonEmpty(ch.ContentID, ch.Version)}
		if ch.Kind == ingestion.ChangeUpsert {
			if o, ok := objs[ch.Location]; ok && (o.state == "active" || o.state == "revoked") && o.contentID != "" && o.contentID == p.contentID && !o.emptied {
				p.skip = "unchanged"
				out = append(out, p)
				continue
			}
			// An ACL-enforced source, or a provider that maps per-object
			// permissions in any acl mode, must refetch: a stored snapshot
			// does not carry the permission tags, and stale or missing tags
			// must never stand in for the provider's current ACL.
			if snap, ok := snaps[ch.Location+"\x00"+ch.Version]; ok && !src.ACLEnforced() && !traitsOf(src.Provider).perObjectACL {
				snap := snap
				p.snap = &snap
				out = append(out, p)
				continue
			}
			snap, err := c.Fetch(ctx, ingestion.ImmutableSourceRef{SourceID: src.ID, Location: ch.Location, Version: ch.Version})
			switch {
			case err == nil:
				p.snap = &snap
			case errors.Is(err, ingestion.ErrContentRejected), errors.Is(err, safehttp.ErrTooLarge):
				// A fetch names one object version, so an oversized
				// response is a property of that version, not an outage.
				p.reject = "content-policy"
			case errors.Is(err, ingestion.ErrNotFound):
				p.skip = "vanished"
			case errors.Is(err, ingestion.ErrVersionMoved):
				p.skip = "moved"
			default:
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *Syncer) lookup(ctx context.Context, sourceID, connectionID string, locations []string) (map[string]known, map[string]ingestion.Snapshot, error) {
	objs := map[string]known{}
	snaps := map[string]ingestion.Snapshot{}
	if len(locations) == 0 {
		return objs, snaps, nil
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT o.location, o.state, o.version, o.content_id, o.digest,
				(o.state='active' AND sn.id IS NOT NULL AND sn.content='' AND sn.purged_at IS NULL)
			FROM source_objects o LEFT JOIN source_snapshots sn ON sn.workspace_id=o.workspace_id AND sn.id=o.snapshot_id
			WHERE o.workspace_id=$1 AND o.source_id=$2 AND o.location=ANY($3)`,
			s.Workspace, sourceID, locations)
		if err != nil {
			return err
		}
		for rows.Next() {
			var loc string
			var k known
			if err := rows.Scan(&loc, &k.state, &k.version, &k.contentID, &k.digest, &k.emptied); err != nil {
				rows.Close()
				return err
			}
			objs[loc] = k
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT location, revision, digest, original_digest, content, classification, provider_metadata FROM source_snapshots
			WHERE workspace_id=$1 AND connection_id=$2 AND location=ANY($3) AND content<>'' AND purged_at IS NULL`, s.Workspace, connectionID, locations)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sn ingestion.Snapshot
			var content string
			var meta []byte
			if err := rows.Scan(&sn.Location, &sn.Version, &sn.Digest, &sn.OriginalDigest, &content, &sn.Classification, &meta); err != nil {
				return err
			}
			sn.SourceID, sn.Content = sourceID, []byte(content)
			if err := json.Unmarshal(meta, &sn.Metadata); err != nil {
				return fmt.Errorf("decode snapshot metadata: %w", err)
			}
			snaps[sn.Location+"\x00"+sn.Version] = sn
		}
		return rows.Err()
	})
	return objs, snaps, err
}

type applied struct {
	changes, snapshots, rejected, skipped, tombstones int
}

func (s *Syncer) apply(ctx context.Context, src config.Source, conn Connection, cp checkpoint, cursor ingestion.Cursor, page ingestion.ChangePage, items []prepared, pageNo int) (applied, error) {
	var out applied
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		out = applied{}
		// One writer per workspace keeps recorded_at order equal to commit
		// order, which the drift scanner's cursor relies on.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "source-sync:"+s.Workspace); err != nil {
			return err
		}
		cur, err := s.loadCheckpoint(ctx, tx, src.ID, true)
		if err != nil {
			return err
		}
		if cur.cursor != string(cursor) || cur.batch != cp.batch {
			return ErrCheckpointMoved
		}
		full := cp.full || page.Full
		for _, it := range items {
			if err := s.applyOne(ctx, tx, src, conn, cp.batch, page.Full, it, &out); err != nil {
				return err
			}
		}
		if !page.More && full && page.ListsAll && page.Flag != ingestion.FlagTreeTruncated {
			if err := s.inferDeletions(ctx, tx, src, conn, cp.batch, page.Head, &out); err != nil {
				return err
			}
		}
		if s.BeforeCheckpoint != nil {
			if err := s.BeforeCheckpoint(src.ID, pageNo); err != nil {
				return err
			}
		}
		now := s.now()
		storedCursor := string(page.Next)
		if page.More {
			_, err = tx.Exec(ctx, `UPDATE source_checkpoints SET cursor=$3, full_scan=$4, flag=CASE WHEN $5<>'' THEN $5 ELSE flag END, updated_at=$6
				WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, src.ID, storedCursor, full, page.Flag, now)
			return err
		}
		rescan := 0
		if page.Flag == ingestion.FlagNonFastForward || cp.flag == ingestion.FlagNonFastForward {
			rescan = 1
		}
		_, err = tx.Exec(ctx, `UPDATE source_checkpoints SET cursor=$3, head=CASE WHEN $4<>'' THEN $4 ELSE head END, scanning=false, full_scan=false,
			flag=$5, scans=scans+1, full_rescans=full_rescans+$6, last_scan_at=$7, last_success_at=$7, last_error_code='', consecutive_failures=0, updated_at=$7
			WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, src.ID, storedCursor, page.Head, firstNonEmpty(page.Flag, cp.flag), rescan, now)
		return err
	})
	switch {
	case err == nil:
		return out, nil
	case errors.Is(err, ErrCheckpointMoved), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return applied{}, err
	}
	return applied{}, fmt.Errorf("%w: %w", errStore, err)
}

// objectTags is what source_objects stores. Nil tags mean the connector makes
// no ACL claim: the source's default_authz_tags apply when set, otherwise a
// source that does not enforce ACLs stores the empty set (the workspace
// decision). An enforced source with no usable principal is stored as
// acl:unknown so the empty set is not treated as visible to every caller.
func objectTags(src config.Source, tags []string) []string {
	if tags == nil {
		if def := src.DefaultTags(); len(def) > 0 {
			return def
		}
		if !src.ACLEnforced() {
			return []string{}
		}
	}
	out := akfsource.NormalizeTags(tags)
	if src.ACLEnforced() && len(out) == 0 {
		return []string{akfsource.TagACLUnknown}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// objectApply applies one prepared change to its locked source_objects row
// inside the page transaction.
type objectApply struct {
	s        *Syncer
	tx       pgx.Tx
	src      config.Source
	conn     Connection
	batch    string
	fullPage bool
	it       prepared
	// obj is the row as locked; exists is false when there is none yet.
	obj    known
	exists bool
	out    *applied
}

// changeRow is one source_changes row. Empty strings are stored as empty
// (SnapshotID as NULL).
type changeRow struct {
	Kind, State, RejectCode, Digest, SnapshotID string
}

func (s *Syncer) applyOne(ctx context.Context, tx pgx.Tx, src config.Source, conn Connection, batch string, fullPage bool, it prepared, out *applied) error {
	a := objectApply{s: s, tx: tx, src: src, conn: conn, batch: batch, fullPage: fullPage, it: it, out: out}
	err := tx.QueryRow(ctx, `SELECT state, version, content_id, digest FROM source_objects WHERE workspace_id=$1 AND source_id=$2 AND location=$3 FOR UPDATE`,
		s.Workspace, src.ID, it.change.Location).Scan(&a.obj.state, &a.obj.version, &a.obj.contentID, &a.obj.digest)
	switch {
	case err == nil:
		a.exists = true
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return err
	}
	switch it.change.Kind {
	case ingestion.ChangeUpsert:
		return a.upsert(ctx)
	case ingestion.ChangeDelete, ingestion.ChangePermissionChange:
		return a.tombstone(ctx)
	}
	return nil
}

// seen marks the object as listed by this scan batch. Only a full listing
// page counts, since only a full scan infers deletions from absence.
func (a *objectApply) seen(ctx context.Context) error {
	if !a.fullPage || !a.exists {
		return nil
	}
	ch := a.it.change
	_, err := a.tx.Exec(ctx, `UPDATE source_objects SET last_seen_batch=$4 WHERE workspace_id=$1 AND source_id=$2 AND location=$3`,
		a.s.Workspace, a.src.ID, ch.Location, a.batch)
	return err
}

// insertChange records one change. It reports whether the row is new; a
// repeat of the same (location, version, kind) is not.
func (a *objectApply) insertChange(ctx context.Context, row changeRow) (bool, error) {
	ch := a.it.change
	previousVersion, previousDigest := "", ""
	if a.exists && a.obj.state == "active" {
		previousVersion, previousDigest = a.obj.version, a.obj.digest
	}
	tag, err := a.tx.Exec(ctx, `INSERT INTO source_changes(workspace_id,id,source_id,location,version,kind,state,reject_code,detail,digest,content_id,previous_version,previous_digest,
		snapshot_id,batch_id,observed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULLIF($14,'')::uuid,$15,$16)
		ON CONFLICT (workspace_id,source_id,location,version,kind) DO NOTHING`,
		a.s.Workspace, uuid.NewString(), a.src.ID, ch.Location, ch.Version, row.Kind, row.State, row.RejectCode, safeDetail(ch.Detail), row.Digest, a.it.contentID,
		previousVersion, previousDigest, row.SnapshotID, a.batch, ch.ObservedAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// reject records a rejected upsert and counts it when it is new.
func (a *objectApply) reject(ctx context.Context, code string) (bool, error) {
	inserted, err := a.insertChange(ctx, changeRow{Kind: "upsert", State: "rejected", RejectCode: code})
	if err != nil {
		return false, err
	}
	if inserted {
		a.out.rejected++
	}
	return inserted, nil
}

func (a *objectApply) upsert(ctx context.Context) error {
	s, tx, src, ch, it := a.s, a.tx, a.src, a.it.change, a.it
	switch {
	case it.skip == "unchanged":
		return a.seen(ctx)
	case it.skip != "":
		a.out.skipped++
		return a.seen(ctx)
	case it.reject != "":
		if _, err := a.reject(ctx, it.reject); err != nil {
			return err
		}
		return a.seen(ctx)
	}
	snap := it.snap
	if snap == nil {
		return errors.New("source snapshot missing")
	}
	if _, pinErr := akfsource.EvidencePin(*snap); pinErr != nil {
		if _, err := a.reject(ctx, "unpinned"); err != nil {
			return err
		}
		return a.seen(ctx)
	}
	snapID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(s.Workspace+"/"+a.conn.ID+"/"+ch.Location+"/"+ch.Version)).String()
	meta, _ := json.Marshal(snap.Metadata) // cannot fail: Metadata holds only strings, ints, bools and a string map
	if len(meta) > 3000 {
		meta = []byte("{}")
	}
	class := Classify(src, ch.Location)
	status, proof := string(snap.Permission.Status), string(snap.Permission.Proof)
	if status != "granted" && status != "denied" {
		status = "unknown"
	}
	if proof != "provider" && proof != "attestation" {
		proof = "none"
	}
	var fetched *time.Time
	if !snap.FetchedAt.IsZero() {
		fetched = &snap.FetchedAt
	}
	tag, err := tx.Exec(ctx, `INSERT INTO source_snapshots(id,workspace_id,connection_id,location,digest,revision,observed_at,acl,content,classification,source_id,identity_state,
		original_digest,permission_status,permission_proof,provider_metadata,fetched_at,batch_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,'{}',$8,$9,$10,'proven',$11,$12,$13,$14,$15,$16)
		ON CONFLICT (workspace_id,connection_id,location,revision) WHERE connection_id IS NOT NULL DO NOTHING`,
		snapID, s.Workspace, a.conn.ID, ch.Location, snap.Digest, ch.Version, s.now(), string(snap.Content), class, src.ID,
		snap.OriginalDigest, status, proof, meta, fetched, a.batch)
	if err != nil {
		return err
	}
	stored := snapID
	if tag.RowsAffected() == 0 {
		var digest, content string
		var purged *time.Time
		if err := tx.QueryRow(ctx, `SELECT id::text, digest, content, purged_at FROM source_snapshots WHERE workspace_id=$1 AND connection_id=$2 AND location=$3 AND revision=$4`,
			s.Workspace, a.conn.ID, ch.Location, ch.Version).Scan(&stored, &digest, &content, &purged); err != nil {
			return err
		}
		if digest != snap.Digest {
			// Never update a stored version. Record the conflict and keep
			// the object as it was.
			inserted, err := a.reject(ctx, "version-conflict")
			if err != nil {
				return err
			}
			if inserted {
				if _, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "source-sync", Action: "source-version-conflict", ObjectType: "source", ObjectID: src.ID,
					Details: map[string]any{"change_kind": "upsert"}}); err != nil {
					return err
				}
			}
			return a.seen(ctx)
		}
		if content == "" && purged == nil {
			if _, err := tx.Exec(ctx, `UPDATE source_snapshots SET content=$3 WHERE workspace_id=$1 AND id=$2`, s.Workspace, stored, string(snap.Content)); err != nil {
				return err
			}
		}
	} else {
		a.out.snapshots++
	}
	if a.exists && a.obj.state == "revoked" && a.obj.digest == snap.Digest {
		// An operator or the provider withdrew this object. The same content
		// does not bring it back. New content is a new version and does.
		return a.seen(ctx)
	}
	unchanged := a.exists && a.obj.state == "active" && a.obj.digest == snap.Digest
	if !unchanged {
		inserted, err := a.insertChange(ctx, changeRow{Kind: "upsert", State: "recorded", Digest: snap.Digest, SnapshotID: stored})
		if err != nil {
			return err
		}
		if inserted {
			a.out.changes++
		}
	}
	tags := objectTags(src, snap.Permission.AuthzTags)
	_, err = tx.Exec(ctx, `INSERT INTO source_objects(workspace_id,source_id,location,state,version,content_id,digest,snapshot_id,last_seen_batch,authz_tags,updated_at)
		VALUES($1,$2,$3,'active',$4,$5,$6,$7::uuid,$8::uuid,$10,clock_timestamp())
		ON CONFLICT (workspace_id,source_id,location) DO UPDATE SET state='active',version=$4,content_id=$5,digest=$6,snapshot_id=$7::uuid,
		last_seen_batch=CASE WHEN $9 THEN $8::uuid ELSE source_objects.last_seen_batch END,authz_tags=$10,updated_at=clock_timestamp()`,
		s.Workspace, src.ID, ch.Location, ch.Version, it.contentID, snap.Digest, stored, a.batch, a.fullPage, tags)
	return err
}

// tombstone applies a delete or a permission change to an active object.
func (a *objectApply) tombstone(ctx context.Context) error {
	s, tx, src, ch := a.s, a.tx, a.src, a.it.change
	if !a.exists || a.obj.state != "active" {
		a.out.skipped++
		return nil
	}
	inserted, err := a.insertChange(ctx, changeRow{Kind: string(ch.Kind), State: "recorded"})
	if err != nil {
		return err
	}
	if inserted {
		a.out.changes++
	}
	// The object really moved from active, so count the tombstone and
	// withdraw below even when this (location,version,kind) was already
	// recorded by an earlier delete of the same id.
	a.out.tombstones++
	next := "deleted"
	if ch.Kind == ingestion.ChangePermissionChange {
		next = "revoked"
	}
	if _, err := tx.Exec(ctx, `UPDATE source_objects SET state=$5,version=$4,updated_at=clock_timestamp() WHERE workspace_id=$1 AND source_id=$2 AND location=$3`,
		s.Workspace, src.ID, ch.Location, ch.Version, next); err != nil {
		return err
	}
	if ch.Kind == ingestion.ChangePermissionChange || a.conn.WithdrawOnDelete {
		revKind, reason := KindDeleted, "object-deleted"
		if ch.Kind == ingestion.ChangePermissionChange {
			revKind, reason = KindPermissionChange, "object-permission-change"
		}
		if _, err := RevokeTx(ctx, tx, s.Workspace, RevokeRequest{SourceID: src.ID, Location: ch.Location, Kind: revKind, Reason: reason, Actor: "source-sync", Purge: true}); err != nil {
			return err
		}
	}
	return nil
}

func safeDetail(d string) string {
	if len(d) > 48 || strings.Trim(d, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return ""
	}
	return d
}

// inferDeletions tombstones objects that a complete listing did not return.
// It runs only for a provider whose listing is complete, and never when the
// listing is empty but objects are known: an empty answer is more likely a
// misconfiguration or an outage than a mass deletion.
func (s *Syncer) inferDeletions(ctx context.Context, tx pgx.Tx, src config.Source, conn Connection, batch, head string, out *applied) error {
	var listed, active int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE last_seen_batch=$3::uuid), count(*) FILTER (WHERE state='active') FROM source_objects
		WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, src.ID, batch).Scan(&listed, &active); err != nil {
		return err
	}
	if listed == 0 && active > 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT location, version, digest FROM source_objects WHERE workspace_id=$1 AND source_id=$2 AND state='active'
		AND last_seen_batch IS DISTINCT FROM $3::uuid ORDER BY location`, s.Workspace, src.ID, batch)
	if err != nil {
		return err
	}
	type gone struct{ loc, version, digest string }
	var list []gone
	for rows.Next() {
		var g gone
		if err := rows.Scan(&g.loc, &g.version, &g.digest); err != nil {
			rows.Close()
			return err
		}
		list = append(list, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	version := head
	if version == "" {
		version = "scan-" + batch
	}
	for _, g := range list {
		it := prepared{change: ingestion.Change{SourceID: src.ID, Location: g.loc, Version: version, Kind: ingestion.ChangeDelete, ObservedAt: s.now(), Detail: "absent-from-listing"}}
		if err := s.applyOne(ctx, tx, src, conn, batch, false, it, out); err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) pendingRequests(ctx context.Context, sourceID string) ([]string, error) {
	var ids []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		ids = nil
		rows, err := tx.Query(ctx, `SELECT id::text FROM source_sync_requests WHERE workspace_id=$1 AND source_id=$2 AND state='pending'`, s.Workspace, sourceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

func (s *Syncer) finishRun(ctx context.Context, runID, sourceID string, covered []string, res *Result) error {
	outcome := res.Outcome
	switch outcome {
	case OutcomeComplete, OutcomePartial, OutcomeFailed:
	default:
		outcome = OutcomeFailed
		if res.Outcome == OutcomeRevoked || res.Outcome == OutcomeSkipped {
			outcome = OutcomeComplete
		}
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE source_sync_runs SET finished_at=clock_timestamp(), outcome=$3, error_code=$4, pages=$5, changes_recorded=$6, snapshots_stored=$7
			WHERE workspace_id=$1 AND id=$2`, s.Workspace, runID, outcome, res.Code, res.Pages, res.Changes, res.Snapshots); err != nil {
			return err
		}
		if outcome == OutcomeComplete {
			if _, err := tx.Exec(ctx, `UPDATE source_sync_requests SET state='done' WHERE workspace_id=$1 AND source_id=$2 AND state='pending' AND id::text=ANY($3)`, s.Workspace, sourceID, covered); err != nil {
				return err
			}
		}
		if res.Outcome != OutcomeComplete || res.Changes > 0 || res.Rejected > 0 {
			_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "source-sync", Action: "source-sync", ObjectType: "source", ObjectID: sourceID, RequestID: runID,
				Details: map[string]any{"outcome": res.Outcome, "code": res.Code, "pages": res.Pages, "changes": res.Changes, "snapshots": res.Snapshots,
					"rejected": res.Rejected, "tombstones": res.Tombstones, "requests": res.Requests, "flag": res.Flag}})
			return err
		}
		return nil
	})
}
