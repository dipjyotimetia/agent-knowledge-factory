package experience

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
)

// ErrForbidden means the credential may not submit experience.
var ErrForbidden = errors.New("credential may not submit experience")

// Service is the ingestion boundary. It fails closed: a disabled service, a
// missing store or a principal without a stable actor accepts nothing.
type Service struct {
	Store  Store
	Config config.Experience
	// Clock supplies the receive time. Nil means time.Now. Tests inject a
	// fixed clock.
	Clock func() time.Time

	metrics metrics
}

// NewService builds a service over the application database connection.
func NewService(db *postgres.DB, cfg config.Experience) *Service {
	return &Service{Store: Store{DB: db}, Config: cfg}
}

// Enabled reports whether ingestion is configured on and backed by a store.
func (s *Service) Enabled() bool {
	return s != nil && s.Config.Enabled && s.Store.DB != nil
}

// Limits returns the effective bounds.
func (s *Service) Limits() Limits { return LimitsFrom(s.Config) }

// Now returns the service clock.
func (s *Service) Now() time.Time { return s.now() }

func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

// IngestNative accepts a native batch from an authenticated agent. Workspace
// and actor come from the principal only. Batch-level failures return an
// error and persist nothing; per-event failures appear as rejected receipts.
func (s *Service) IngestNative(ctx context.Context, principal auth.Principal, raw []byte) (Result, error) {
	if !s.Enabled() {
		return Result{}, ErrDisabled
	}
	if principal.Role != auth.RoleAgent {
		return Result{}, ErrForbidden
	}
	if !domain.ValidActorID(principal.ActorID) {
		return Result{}, ErrActorRequired
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	lim := s.Limits()
	batch, err := DecodeBatch(raw, lim)
	if err != nil {
		return Result{}, err
	}
	now := s.now()
	items := make([]Item, len(batch.Events))
	for i, rawEvent := range batch.Events {
		items[i] = Item{Index: i, ActorID: principal.ActorID}
		items[i].Decoded, items[i].Reject = DecodeEvent(rawEvent, now, lim)
	}
	return s.commit(ctx, CommitInput{
		WorkspaceID: principal.WorkspaceID, Source: SourceNative, Items: items, Now: now, Limits: lim,
		BatchID: uuid.NewString(), RateActor: principal.ActorID,
	})
}

// Import is a trusted operator import. Every run must be bound to an owning
// actor in Owners; an unmapped run is rejected. The import is audited under
// OperatorActor and is exempt from the per-actor quota.
type Import struct {
	WorkspaceID   string
	OperatorActor string
	Source        Source
	Owners        map[string]string
	// Events are raw envelopes. They go through the same strict decoder as the
	// HTTP path, so an adapter cannot bypass validation.
	Events []json.RawMessage
}

// EncodeEnvelopes marshals adapter output for Import.
func EncodeEnvelopes(envelopes []Envelope) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(envelopes))
	for _, env := range envelopes {
		raw, err := json.Marshal(env)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

// Import normalises and stores adapter output through the same validation as
// the HTTP path. It commits in batches of at most MaxEventsPerBatch events.
// Re-running an import is idempotent because client event IDs are stable.
func (s *Service) Import(ctx context.Context, in Import) (Result, error) {
	if !s.Enabled() {
		return Result{}, ErrDisabled
	}
	if !domain.ValidActorID(in.OperatorActor) {
		return Result{}, ErrActorRequired
	}
	lim := s.Limits()
	var all Result
	for start := 0; start < len(in.Events); start += lim.MaxEventsPerBatch {
		end := min(start+lim.MaxEventsPerBatch, len(in.Events))
		now := s.now()
		items := make([]Item, 0, end-start)
		for i, raw := range in.Events[start:end] {
			item := Item{Index: i, ActorID: in.OperatorActor}
			var probe struct {
				RunID string `json:"run_id"`
			}
			if err := json.Unmarshal(raw, &probe); err != nil {
				item.Reject = reject(ReasonMalformed)
			} else if owner, ok := in.Owners[probe.RunID]; ok && domain.ValidActorID(owner) {
				item.ActorID = owner
				item.Decoded, item.Reject = DecodeEvent(raw, now, lim)
			} else {
				item.Reject = reject(ReasonOwnerUnmapped)
			}
			items = append(items, item)
		}
		res, err := s.commit(ctx, CommitInput{
			WorkspaceID: in.WorkspaceID, OperatorActor: in.OperatorActor, Source: in.Source, Items: items, Now: now,
			Limits: lim, BatchID: uuid.NewString(),
		})
		if err != nil {
			return all, err
		}
		for _, receipt := range res.Receipts {
			receipt.Index += start
			all.Receipts = append(all.Receipts, receipt)
		}
		all.BatchID = res.BatchID
	}
	return all, nil
}

func (s *Service) commit(ctx context.Context, in CommitInput) (Result, error) {
	res, err := s.Store.Commit(ctx, in)
	if err != nil {
		return Result{}, err
	}
	s.metrics.record(in, res)
	return res, nil
}

// Metrics is a process-local, low-cardinality snapshot. Labels are fixed
// outcome and reason-code names; no run, actor or payload value appears.
type Metrics struct {
	Accepted         int64            `json:"accepted"`
	Duplicate        int64            `json:"duplicate"`
	Rejected         int64            `json:"rejected"`
	UnknownOutcome   int64            `json:"unknown_outcome"`
	RejectedByReason map[string]int64 `json:"rejected_by_reason"`
}

// Metrics returns the counters since process start.
func (s *Service) Metrics() Metrics { return s.metrics.snapshot() }

type metrics struct {
	mu sync.Mutex
	m  Metrics
}

func (m *metrics) record(in CommitInput, res Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m.RejectedByReason == nil {
		m.m.RejectedByReason = map[string]int64{}
	}
	for _, receipt := range res.Receipts {
		// The process counters of the scrape endpoint use fixed label sets, so an
		// unexpected event type or reason is recorded as "other".
		telemetry.ExperienceEvents.Inc(string(in.Items[receipt.Index].Decoded.Event.Type), string(receipt.Status))
		if ev := in.Items[receipt.Index].Decoded.Event; ev.Type == TypeHumanFlagged && ev.FlagReason != "" {
			telemetry.ExperienceFlags.Inc(string(ev.FlagReason), string(receipt.Status))
		}
		switch receipt.Status {
		case StatusAccepted:
			m.m.Accepted++
			ev := in.Items[receipt.Index].Decoded.Event
			if ev.Type == TypeRunCompleted && completionOutcome(StoredEvent{Event: ev}) == OutcomeUnknown {
				m.m.UnknownOutcome++
			}
		case StatusDuplicate:
			m.m.Duplicate++
		case StatusRejected:
			m.m.Rejected++
			m.m.RejectedByReason[receipt.Reason]++
			telemetry.ExperienceRejections.Inc(receipt.Reason)
		}
	}
}

func (m *metrics) snapshot() Metrics {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.m
	out.RejectedByReason = map[string]int64{}
	reasons := slices.Sorted(maps.Keys(m.m.RejectedByReason))
	for _, reason := range reasons {
		out.RejectedByReason[reason] = m.m.RejectedByReason[reason]
	}
	return out
}
