package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// Discovery and drain bounds. One run makes at most MaxDiscoveryScans scan
// calls; the next run resumes from the stored checkpoint. One drain run
// enqueues at most MaxDrainPages pages of open gaps.
const (
	MaxDiscoveryScans = 50
	MaxDrainPages     = 200
	drainPageSize     = 50
	maxDriftScans     = 5
)

// Dispatcher starts queued investigation attempts (workflows.AttemptStarter).
type Dispatcher interface {
	Dispatch(context.Context) error
}

// Drain pages every open canonical gap into the investigation queue and
// dispatches it. It first refreshes the proposal base and runs the knowledge
// scan, as the scheduled drain always did.
type Drain struct {
	Store    investigation.Store
	Starter  Dispatcher
	Base     func(context.Context) error
	Scan     func(context.Context) error
	pageSize int
}

// Run enqueues and dispatches until no open gap remains or the page bound is
// reached.
func (d Drain) Run(ctx context.Context) error {
	if d.Base != nil {
		if err := d.Base(ctx); err != nil && !errors.Is(err, publication.ErrHeld) {
			return fmt.Errorf("proposal base: %w", err)
		}
	}
	if d.Scan != nil {
		if err := d.Scan(ctx); err != nil {
			return fmt.Errorf("knowledge scan: %w", err)
		}
	}
	size := d.pageSize
	if size <= 0 {
		size = drainPageSize
	}
	after := ""
	for range MaxDrainPages {
		ids, err := d.Store.Page(ctx, after)
		if err != nil {
			return fmt.Errorf("gap page: %w", err)
		}
		for _, id := range ids {
			if _, err := d.Store.Enqueue(ctx, id); err != nil && !errors.Is(err, investigation.ErrTerminal) {
				return fmt.Errorf("enqueue gap: %w", err)
			}
		}
		if err := d.Starter.Dispatch(ctx); err != nil {
			return fmt.Errorf("dispatch: %w", err)
		}
		if len(ids) < size {
			return nil
		}
		after = ids[len(ids)-1]
	}
	return nil
}

// Retention enforces the workspace's data retention.
type Retention struct {
	DB        *postgres.DB
	Workspace string
	Batch     int
}

// Run deletes expired rows in batches.
func (r Retention) Run(ctx context.Context) error {
	batch := r.Batch
	if batch <= 0 {
		batch = 1000
	}
	if err := r.DB.EnforceRetention(ctx, r.Workspace, postgres.RetentionOptions{BatchSize: batch}); err != nil {
		return fmt.Errorf("retention: %w", err)
	}
	return nil
}

// Reembed embeds served sections until the current model version is caught
// up. Section text stays in this process: errors carry no provider detail.
type Reembed struct {
	Index     *index.Service
	Engine    retrieval.Engine
	Workspace string
	Batch     int
}

// Run embeds batch after batch until nothing storable is pending.
func (r Reembed) Run(ctx context.Context) error {
	if r.Engine.Embedder == nil || r.Index == nil {
		return nil
	}
	limit := r.Batch
	if limit <= 0 {
		limit = 32
	}
	src := retrieval.PublishedSource(r.Index, r.Workspace)
	cursor := ""
	for {
		got, err := r.Engine.EmbedPendingAfter(ctx, src, cursor, limit)
		if err != nil {
			if vec, ok := errors.AsType[*retrieval.VectorError](err); errors.Is(err, retrieval.ErrNotApproved) || (ok && !vec.Transient()) {
				return errors.New("re-embed is not configured")
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("re-embed batch incomplete")
		}
		// Withheld sections are counted and skipped, not retried, so they
		// cannot starve the queue.
		if got.Last == "" {
			return nil
		}
		cursor = got.Last
	}
}

// Discovery scans new experience, links eligible candidates to gaps through
// the outbox, retires stale candidates and mines human steering.
type Discovery struct {
	Service *discovery.Service
}

// DiscoveryResult is the counts one run produced. It holds no event, run or
// candidate content.
type DiscoveryResult struct {
	Scans             int
	EventsRead        int
	CandidatesCreated int
	BecameEligible    int
	Claimed           int
	GapsCreated       int
	Started           int
	Failed            int
	Backlog           int
	Expired           int
	Mined             int
	More              bool
}

// Run runs one discovery pass.
func (d Discovery) Run(ctx context.Context) error {
	_, err := d.Pass(ctx)
	return err
}

// Pass makes at most MaxDiscoveryScans scans, then dispatches, expires and
// mines once. A failed scan stops the pass before anything is dispatched, and
// the stored checkpoint stays where it was.
func (d Discovery) Pass(ctx context.Context) (DiscoveryResult, error) {
	var out DiscoveryResult
	for range MaxDiscoveryScans {
		scan, err := d.Service.Scan(ctx)
		if err != nil {
			return out, discoveryError("scan", err)
		}
		out.Scans++
		out.EventsRead += scan.EventsRead
		out.CandidatesCreated += scan.CandidatesCreated
		out.BecameEligible += scan.BecameEligible
		out.More = scan.More
		if !scan.More {
			break
		}
	}
	dispatch, err := d.Service.Dispatch(ctx)
	if err != nil {
		return out, discoveryError("dispatch", err)
	}
	out.Claimed, out.GapsCreated, out.Started, out.Failed, out.Backlog = dispatch.Claimed, dispatch.Created, dispatch.Started, dispatch.Failed, dispatch.Backlog
	expired, err := d.Service.Expire(ctx)
	if err != nil {
		return out, discoveryError("expire", err)
	}
	out.Expired = expired.Expired
	if out.Mined, err = d.Service.MineSteering(ctx); err != nil {
		return out, discoveryError("steering", err)
	}
	return out, nil
}

func discoveryError(step string, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, discovery.ErrDisabled), errors.Is(err, discovery.ErrNotConfigured):
		return errors.New("learning discovery is not configured")
	case errors.Is(err, discovery.ErrStaleCheckpoint):
		return errors.New("learning discovery checkpoint moved")
	}
	return fmt.Errorf("learning discovery %s: %w", step, err)
}

// Sources reconciles the source registry, syncs every due source and turns
// recorded changes into drift candidates. A failing source never stops the
// next one. Errors name the step, never a URL, cursor or provider message.
type Sources struct {
	Syncer *sources.Syncer
	// Drift is optional: without learning discovery changes are still
	// recorded, and no candidate is made.
	Drift *discovery.Service
	// Force ignores each source's poll interval.
	Force bool
	// OnSource, when set, receives each source's result (tests and logs).
	OnSource func(sources.Result, error)
}

// SourcesResult is one pass: the registry change, each source's counts and
// codes, and the drift scan. It holds no URL, cursor, token or content.
type SourcesResult struct {
	Registered int
	Revoked    int
	Sources    []sources.Result
	Drift      discovery.DriftResult
}

// Run runs one pass over the configured sources.
func (s Sources) Run(ctx context.Context) error {
	_, err := s.Pass(ctx)
	return err
}

// Pass reconciles, syncs each source in turn and scans for drift.
func (s Sources) Pass(ctx context.Context) (SourcesResult, error) {
	var out SourcesResult
	reg, err := s.Syncer.Reconcile(ctx, s.Syncer.Sources)
	if err != nil {
		return out, sourceError("reconcile", err)
	}
	out.Registered, out.Revoked = reg.Registered, reg.Revoked
	failed := 0
	for _, id := range s.Syncer.SourceIDs() {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		res, err := s.syncOne(ctx, id)
		out.Sources = append(out.Sources, res)
		if s.OnSource != nil {
			s.OnSource(res, err)
		}
		if err != nil {
			failed++
		}
	}
	if s.Drift != nil && s.Drift.Enabled() {
		for range maxDriftScans {
			res, err := s.Drift.ScanDrift(ctx)
			if err != nil {
				return out, sourceError("drift scan", err)
			}
			out.Drift.ChangesRead += res.ChangesRead
			out.Drift.CandidatesCreated += res.CandidatesCreated
			out.Drift.BecameEligible += res.BecameEligible
			out.Drift.CandidatesTouched += res.CandidatesTouched
			out.Drift.Skipped += res.Skipped
			out.Drift.Unlinked += res.Unlinked
			out.Drift.More = res.More
			if !res.More {
				break
			}
		}
	}
	if failed > 0 {
		return out, fmt.Errorf("%d source sync(s) failed", failed)
	}
	return out, nil
}

func (s Sources) syncOne(ctx context.Context, id string) (sources.Result, error) {
	if !s.Force {
		due, err := s.Syncer.Due(ctx, id)
		if err != nil {
			return sources.Result{SourceID: id, Outcome: "failed"}, sourceError("due check", err)
		}
		if !due {
			return sources.Result{SourceID: id, Outcome: "skipped", Code: "not-due"}, nil
		}
	}
	res, err := s.Syncer.SyncSource(ctx, id, "schedule")
	if err != nil {
		return sources.Result{SourceID: id, Outcome: "failed", Code: "sync-failed"}, sourceError("sync", err)
	}
	return res, nil
}

func sourceError(step string, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, sources.ErrUnknownSource), errors.Is(err, discovery.ErrDisabled), errors.Is(err, discovery.ErrNotConfigured):
		return errors.New("source sync is not configured")
	}
	return fmt.Errorf("source %s incomplete", step)
}
