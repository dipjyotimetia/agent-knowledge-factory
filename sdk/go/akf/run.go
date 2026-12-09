package akf

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// RunOptions describes a task run for WithRun.
type RunOptions struct {
	// RunID names the run. Empty generates a random one. Use your own to make
	// the run's events reproducible: event IDs derive from it.
	RunID string
	// TaskKind is a short identifier of the kind of task, for example
	// payment-reconciliation.
	TaskKind string
	// AgentVersion, Model and ActiveRevision are optional run metadata.
	// ActiveRevision is a commit SHA or "unknown".
	AgentVersion   string
	Model          string
	ActiveRevision string
}

// Run records one task run's events and keeps its reads on one release.
//
// Event IDs are RunID plus a sequence number, and timestamps are fixed when an
// event is recorded, so submitting the same events again (after a failure the
// client could not classify) is a duplicate, never a second event.
type Run struct {
	c    *Client
	id   string
	opts RunOptions

	// flushMu serializes Flush: two overlapping flushes would send the same
	// batch and then both trim it, dropping events that were never sent.
	flushMu    sync.Mutex
	mu         sync.Mutex
	seq        int64
	gaps       int
	pending    []Event
	dropped    int
	sessionID  string
	releaseSHA string
	stale      bool
	// disabled is set once the service answered experience_disabled: events
	// are no longer recorded or sent.
	disabled bool
}

// ID is the run's stable identifier.
func (r *Run) ID() string { return r.id }

// Pending is the number of recorded events not yet accepted by the service.
func (r *Run) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// MaxPendingEvents bounds a run's unsent events. Past it, new events are
// dropped and counted in Dropped; run.completed is always kept.
const MaxPendingEvents = 10 * MaxEventsPerBatch

// Dropped is the number of events the run discarded without the service
// accepting them: events recorded past MaxPendingEvents, and batches the
// service refused as a whole with an error a retry cannot fix. Events the
// service rejected one by one are reported in *EventsRejectedError instead.
func (r *Run) Dropped() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// ExperienceDisabled reports whether the service refused this run's events
// because experience ingestion is off. The events were dropped; the run's
// reads and gap reports are unaffected.
func (r *Run) ExperienceDisabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.disabled
}

// WithRun runs fn as one task run. It records run.started before fn and
// run.completed after it (success when fn returns nil, cancelled when ctx
// ended, failure otherwise), submits the events, and returns fn's error. If fn
// succeeded but the events could not be submitted, that error is returned and
// run.Flush can be called again: the events are kept and are safe to resend.
// When the service does not accept events at all (ErrExperienceDisabled), the
// events are dropped, run.ExperienceDisabled reports it, and WithRun returns
// fn's error: a run is not a failure because its telemetry is off.
func (c *Client) WithRun(ctx context.Context, opts RunOptions, fn func(ctx context.Context, run *Run) error) error {
	id := opts.RunID
	if id == "" {
		suffix, err := randomID(OpSubmitEvents)
		if err != nil {
			return err
		}
		id = "run-" + suffix
	}
	if len(id) > 90 || !validID(id) {
		return &Error{Op: string(OpSubmitEvents), Code: "invalid_request", Message: "run id must be 1 to 90 letters, digits, '.', '_', ':' or '-'"}
	}
	r := &Run{c: c, id: id, opts: opts}
	attrs := &EventAttributes{AgentVersion: opts.AgentVersion, Model: opts.Model, ActiveRevision: opts.ActiveRevision}
	if *attrs == (EventAttributes{}) {
		attrs = nil
	}
	r.record(Event{Type: EventRunStarted, TaskKind: opts.TaskKind, Attributes: attrs})
	runErr := fn(ctx, r)
	outcome, code := OutcomeSuccess, ""
	switch {
	case runErr == nil:
	case errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || ctx.Err() != nil:
		outcome, code = OutcomeCancelled, "cancelled"
	default:
		outcome, code = OutcomeFailure, "task_error"
	}
	r.record(Event{Type: EventRunCompleted, Outcome: outcome, ErrorCode: code})
	// Submit even when the caller's context ended, within a bounded grace, so a
	// cancelled run is still reported as cancelled.
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if flushErr := r.Flush(flushCtx); flushErr != nil && runErr == nil && !errors.Is(flushErr, ErrExperienceDisabled) {
		return flushErr
	}
	return runErr
}

func validID(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || (i > 0 && (r == '.' || r == '_' || r == ':' || r == '-'))
		if !ok {
			return false
		}
	}
	return true
}

// record appends an event with the next sequence number and a stable ID.
func (r *Run) record(e Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disabled {
		return
	}
	if len(r.pending) >= MaxPendingEvents && e.Type != EventRunCompleted {
		r.dropped++
		return
	}
	e.RunID = r.id
	e.Sequence = r.seq
	e.ClientEventID = fmt.Sprintf("%s:%d", r.id, r.seq)
	e.OccurredAt = r.c.clock().UTC()
	r.seq++
	r.pending = append(r.pending, e)
}

// Search runs a search pinned to this run's release. The first read fixes the
// release. If the active release has changed since, the call fails with
// ErrRevisionChanged and the run refuses further reads until
// AcknowledgeRevisionChange. The client never moves a task to a new release.
func (r *Run) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	session, err := r.pin()
	if err != nil {
		return nil, err
	}
	if req.ReleaseSessionID == "" {
		req.ReleaseSessionID = session
	}
	resp, err := r.c.Search(ctx, req)
	if err != nil {
		return nil, r.observe(err)
	}
	r.adopt(resp.ReleaseSessionID, resp.ReleaseSHA)
	refs := make([]KnowledgeRef, 0, len(resp.Results))
	for _, h := range resp.Results {
		refs = appendRef(refs, h.URI, orUnknown(resp.ReleaseSHA, h.Revision))
	}
	r.recordRetrieval(refs)
	return resp, nil
}

// Context assembles cited text pinned to this run's release. See Search.
func (r *Run) Context(ctx context.Context, req ContextRequest) (*ContextBundle, error) {
	session, err := r.pin()
	if err != nil {
		return nil, err
	}
	if req.ReleaseSessionID == "" {
		req.ReleaseSessionID = session
	}
	bundle, err := r.c.Context(ctx, req)
	if err != nil {
		return nil, r.observe(err)
	}
	r.adopt(bundle.ReleaseSessionID, bundle.ReleaseSHA)
	refs := make([]KnowledgeRef, 0, len(bundle.Items))
	for _, it := range bundle.Items {
		if it.Reason == ContextReasonStandard {
			continue
		}
		refs = appendRef(refs, it.URI, orUnknown(bundle.ReleaseSHA, it.Revision))
	}
	r.recordRetrieval(refs)
	return bundle, nil
}

// orUnknown returns the first value that is a commit SHA, or "unknown". An
// event's knowledge reference carries a Git revision and the service rejects
// anything else.
func orUnknown(values ...string) string {
	for _, v := range values {
		if isSHA(v) {
			return v
		}
	}
	return "unknown"
}

func isSHA(v string) bool {
	if len(v) < 7 || len(v) > 64 {
		return false
	}
	for _, r := range v {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func appendRef(refs []KnowledgeRef, uri, sha string) []KnowledgeRef {
	ref := KnowledgeRef{URI: uri, ReleaseSHA: sha}
	if slices.Contains(refs, ref) {
		return refs
	}
	return append(refs, ref)
}

func (r *Run) recordRetrieval(refs []KnowledgeRef) {
	if len(refs) == 0 {
		return
	}
	if len(refs) > 20 {
		refs = refs[:20]
	}
	r.record(Event{Type: EventKnowledgeRetrieved, KnowledgeRefs: refs})
}

func (r *Run) pin() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stale {
		return "", &Error{Code: "revision_changed", Status: 409,
			Message: "the active release changed during this run: call AcknowledgeRevisionChange to restart on the new release"}
	}
	return r.sessionID, nil
}

func (r *Run) adopt(session, sha string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessionID == "" {
		r.sessionID, r.releaseSHA = session, sha
	}
}

func (r *Run) observe(err error) error {
	if errors.Is(err, ErrRevisionChanged) {
		r.mu.Lock()
		r.stale = true
		r.mu.Unlock()
	}
	return err
}

// AcknowledgeRevisionChange lets the run read again after ErrRevisionChanged.
// The next read starts on whatever release is active then. Call it only when
// the task can safely restart: anything already retrieved came from the old one.
func (r *Run) AcknowledgeRevisionChange() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stale, r.sessionID, r.releaseSHA = false, "", ""
}

// ReleaseSHA is the release this run's reads are pinned to, once it has read.
func (r *Run) ReleaseSHA() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.releaseSHA
}

// Used records that the run used knowledge it retrieved.
func (r *Run) Used(uris ...string) {
	r.mu.Lock()
	sha := orUnknown(r.releaseSHA)
	r.mu.Unlock()
	var refs []KnowledgeRef
	for _, u := range uris {
		refs = appendRef(refs, u, sha)
	}
	if len(refs) > 0 {
		r.record(Event{Type: EventKnowledgeUsed, KnowledgeRefs: refs[:min(len(refs), 20)]})
	}
}

// Tool records one tool call the run made.
func (r *Run) Tool(name string, outcome Outcome, took time.Duration, errorCode string) {
	ms := took.Milliseconds()
	r.record(Event{Type: EventToolCompleted, ToolName: name, Outcome: outcome, DurationMS: &ms, ErrorCode: errorCode})
}

// Flag records that the person re-asked, showed frustration or said the
// knowledge was wrong or missing. It sends the reason only: no text and no
// knowledge references. The service attributes it to the knowledge this run
// recorded as retrieved or used. A flag changes nothing by itself; only
// repeated flags from several actors' runs become a gap for review. An
// unknown reason is rejected by the service at Flush.
func (r *Run) Flag(reason FlagReason) {
	r.record(Event{Type: EventHumanFlagged, FlagReason: reason})
}

// ReportGap reports a gap from this run. The run ID is filled in, and when the
// report has no ClientEventID one is derived from the run, so the same run
// reports the same gap once.
func (r *Run) ReportGap(ctx context.Context, report GapReport) (*Gap, error) {
	report.AgentRunID = r.id
	if report.ClientEventID == "" {
		r.mu.Lock()
		r.gaps++
		report.ClientEventID = fmt.Sprintf("%s:gap:%d", r.id, r.gaps)
		r.mu.Unlock()
	}
	return r.c.ReportGap(ctx, report)
}

// Flush submits the recorded events, batch by batch. Events are kept until
// the service accepts them, so a failed Flush can be repeated. A rejected event
// is dropped; every batch is still sent, and the rejections of all batches are
// reported together in one *EventsRejectedError. A batch the service refuses
// as a whole with a non-retryable request error (see Error.Retryable) is
// dropped and counted in Dropped, so it is not resent forever, and that error
// is returned. When the service answers ErrExperienceDisabled the pending
// events are dropped, later events are not recorded, and that error is
// returned once. Flush is safe for concurrent use.
func (r *Run) Flush(ctx context.Context) error {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	var rejectedAll []EventReceipt
	rejection := func() error {
		if len(rejectedAll) == 0 {
			return nil
		}
		return &EventsRejectedError{Receipts: rejectedAll}
	}
	// withRejections keeps err's own type when no earlier batch had a rejection.
	withRejections := func(err error) error {
		if len(rejectedAll) == 0 {
			return err
		}
		return errors.Join(err, rejection())
	}
	for {
		r.mu.Lock()
		n := min(len(r.pending), MaxEventsPerBatch)
		batch := append([]Event(nil), r.pending[:n]...)
		r.mu.Unlock()
		if n == 0 {
			return rejection()
		}
		_, err := r.c.SubmitEvents(ctx, batch)
		var rejected *EventsRejectedError
		if errors.Is(err, ErrExperienceDisabled) {
			r.mu.Lock()
			r.disabled, r.pending = true, nil
			r.mu.Unlock()
			return err
		}
		if err != nil && !errors.As(err, &rejected) {
			if poisonBatch(err) {
				r.mu.Lock()
				r.pending = r.pending[n:]
				r.dropped += n
				r.mu.Unlock()
			}
			return withRejections(err)
		}
		r.mu.Lock()
		r.pending = r.pending[n:]
		r.mu.Unlock()
		if rejected != nil {
			rejectedAll = append(rejectedAll, rejected.Receipts...)
		}
	}
}

// poisonBatch reports whether the service refused a batch in a way resending
// it cannot fix. A credential problem (401, 403) is fixed by the caller and the
// events are kept; a transport or context error is not the service's answer.
func poisonBatch(err error) bool {
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Retryable() {
		return false
	}
	switch apiErr.Status {
	case 401, 403:
		return false
	}
	return apiErr.Status >= 400 && apiErr.Status < 500
}
