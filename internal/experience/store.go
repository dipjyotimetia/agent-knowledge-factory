package experience

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Store persists experience under workspace row-level security. It never
// writes anything but sanitised, typed values.
type Store struct {
	DB *postgres.DB
}

// Item is one event of a batch after decoding. A non-nil Reject records a
// rejection and no event.
type Item struct {
	Index   int
	ActorID string
	Decoded Decoded
	Reject  *RejectError
}

// CommitInput is one batch. Now is the injected receive clock. RateActor is
// the actor whose per-minute quota applies; empty skips the quota, which is
// reserved for audited operator imports.
type CommitInput struct {
	WorkspaceID   string
	OperatorActor string
	Source        Source
	Items         []Item
	Now           time.Time
	Limits        Limits
	BatchID       string
	RateActor     string
}

type itemKey struct{ actor, client string }

// Commit appends a batch in one transaction. A valid event is accepted,
// reported as a duplicate of its earlier identical delivery, or rejected with
// a reason code. A reused idempotency key with a different digest, or an
// exceeded quota, fails the whole batch and persists nothing. Concurrent
// batches in a workspace are serialised so received_at is strictly increasing
// in commit order, which makes a (received_at, id) cursor safe for consumers.
func (s Store) Commit(ctx context.Context, in CommitInput) (Result, error) {
	res := Result{BatchID: in.BatchID, Receipts: make([]Receipt, 0, len(in.Items))}
	err := s.DB.WithWorkspace(ctx, in.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		res.Receipts = res.Receipts[:0]
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "experience:"+in.WorkspaceID); err != nil {
			return err
		}
		var days int
		if err := tx.QueryRow(ctx, `SELECT retention_days FROM workspaces WHERE id=$1`, in.WorkspaceID).Scan(&days); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUnavailable
			}
			return err
		}
		content, receipts := time.Duration(days)*24*time.Hour, time.Duration(2*days)*24*time.Hour
		if in.Limits.RetentionDays > 0 {
			content = time.Duration(in.Limits.RetentionDays) * 24 * time.Hour
			receipts = 2 * content
		}
		if in.Limits.ReceiptRetentionDays > 0 {
			receipts = time.Duration(in.Limits.ReceiptRetentionDays) * 24 * time.Hour
		}
		receipts = max(receipts, content)
		received, err := receiveTime(ctx, tx, in)
		if err != nil {
			return err
		}
		c := &commit{tx: tx, in: in, received: received, content: content, receipts: receipts,
			owners: map[string]string{}, runCount: map[string]int{}, touched: map[string]string{},
			accepted: map[itemKey]Receipt{}, digests: map[itemKey]string{}}
		if err := c.preflight(ctx); err != nil {
			return err
		}
		for _, item := range in.Items {
			receipt, err := c.apply(ctx, item)
			if err != nil {
				return err
			}
			res.Receipts = append(res.Receipts, receipt)
		}
		if err := c.reduceTouched(ctx); err != nil {
			return err
		}
		return c.audit(ctx, res)
	})
	if err != nil {
		return Result{}, fmt.Errorf("commit experience batch: %w", err)
	}
	return res, nil
}

// receiveTime returns a strictly increasing, microsecond-truncated time.
func receiveTime(ctx context.Context, tx pgx.Tx, in CommitInput) (time.Time, error) {
	var last *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(received_at) FROM ingestion_receipts WHERE workspace_id=$1`, in.WorkspaceID).Scan(&last); err != nil {
		return time.Time{}, fmt.Errorf("read last receive time: %w", err)
	}
	now := in.Now.UTC().Truncate(time.Microsecond)
	if last != nil && !now.After(*last) {
		now = last.UTC().Add(time.Microsecond)
	}
	return now, nil
}

type commit struct {
	tx       pgx.Tx
	in       CommitInput
	received time.Time
	content  time.Duration
	receipts time.Duration
	owners   map[string]string
	runCount map[string]int
	touched  map[string]string
	accepted map[itemKey]Receipt
	digests  map[itemKey]string
	// prior holds the accepted receipts that existed before this batch,
	// loaded once by preflight under the workspace lock.
	prior    map[itemKey]existing
	secrets  map[string]bool
	rejected int
}

type existing struct{ receipt, event, digest string }

// preflight detects idempotency conflicts and applies the rate limit before
// any row is written. It loads the batch's earlier accepted receipts in one
// query into c.prior, which apply then reads.
func (c *commit) preflight(ctx context.Context) error {
	batch := map[itemKey]string{}
	var actors, clients []string
	for _, item := range c.in.Items {
		if item.Reject != nil {
			continue
		}
		key := itemKey{item.ActorID, item.Decoded.Event.ClientEventID}
		if _, ok := batch[key]; !ok {
			batch[key] = item.Decoded.Digest
			actors, clients = append(actors, key.actor), append(clients, key.client)
		}
	}
	if err := c.loadPrior(ctx, actors, clients); err != nil {
		return err
	}
	fresh := 0
	clear(batch)
	for _, item := range c.in.Items {
		if item.Reject != nil {
			fresh++
			continue
		}
		key := itemKey{item.ActorID, item.Decoded.Event.ClientEventID}
		if digest, ok := batch[key]; ok {
			if digest != item.Decoded.Digest {
				return ErrConflict
			}
			continue
		}
		batch[key] = item.Decoded.Digest
		found, ok := c.prior[key]
		switch {
		case !ok:
			fresh++
		case found.digest != item.Decoded.Digest:
			return ErrConflict
		}
	}
	if c.in.RateActor == "" || c.in.Limits.RatePerMinute <= 0 {
		return nil
	}
	var recent int
	if err := c.tx.QueryRow(ctx, `SELECT count(*) FROM ingestion_receipts WHERE workspace_id=$1 AND actor_id=$2 AND received_at > $3`,
		c.in.WorkspaceID, c.in.RateActor, c.received.Add(-time.Minute)).Scan(&recent); err != nil {
		return fmt.Errorf("count recent receipts: %w", err)
	}
	if recent+fresh > c.in.Limits.RatePerMinute {
		return ErrRateLimited
	}
	return nil
}

// loadPrior reads the accepted receipts of the given (actor, client event)
// keys in one query.
func (c *commit) loadPrior(ctx context.Context, actors, clients []string) error {
	c.prior = make(map[itemKey]existing, len(actors))
	if len(actors) == 0 {
		return nil
	}
	rows, err := c.tx.Query(ctx, `SELECT actor_id, client_event_id, id::text, event_id::text, payload_digest FROM ingestion_receipts
		WHERE workspace_id=$1 AND status='accepted'
		AND (actor_id, client_event_id) IN (SELECT a, k FROM unnest($2::text[], $3::text[]) AS u(a, k))`,
		c.in.WorkspaceID, actors, clients)
	if err != nil {
		return fmt.Errorf("look up receipts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key itemKey
		var found existing
		if err := rows.Scan(&key.actor, &key.client, &found.receipt, &found.event, &found.digest); err != nil {
			return fmt.Errorf("scan receipt: %w", err)
		}
		c.prior[key] = found
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("look up receipts: %w", err)
	}
	return nil
}

func (c *commit) apply(ctx context.Context, item Item) (Receipt, error) {
	if item.Reject != nil {
		return c.rejectItem(ctx, item, item.Reject)
	}
	ev := item.Decoded.Event
	key := itemKey{item.ActorID, ev.ClientEventID}
	if prior, ok := c.accepted[key]; ok {
		prior.Index, prior.Status = item.Index, StatusDuplicate
		return prior, nil
	}
	if found, ok := c.prior[key]; ok {
		return Receipt{Index: item.Index, ClientEventID: ev.ClientEventID, ReceiptID: found.receipt, EventID: found.event, Status: StatusDuplicate}, nil
	}
	if ev.OccurredAt.Before(c.received.Add(-c.content)) {
		return c.rejectItem(ctx, item, reject(ReasonTimestampExpired))
	}
	if rej, err := c.authorise(ctx, item); err != nil || rej != nil {
		if err != nil {
			return Receipt{}, err
		}
		return c.rejectItem(ctx, item, rej)
	}
	return c.accept(ctx, item)
}

// authorise binds an event to its run and trace. The first actor to submit a
// run owns it. A run that already has a trace record owned by someone else, or
// a trace ID used by another actor, is not available. Reasons are opaque so
// they do not reveal whether another actor's object exists.
func (c *commit) authorise(ctx context.Context, item Item) (*RejectError, error) {
	ev := item.Decoded.Event
	owner, known := c.owners[ev.RunID]
	if !known {
		err := c.tx.QueryRow(ctx, `SELECT actor_id FROM experience_run_summaries WHERE workspace_id=$1 AND run_id=$2`,
			c.in.WorkspaceID, ev.RunID).Scan(&owner)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			var foreign bool
			err = c.tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trace_records WHERE workspace_id=$1 AND agent_run_id=$2 AND owner_actor<>$3)`,
				c.in.WorkspaceID, ev.RunID, item.ActorID).Scan(&foreign)
			if err != nil {
				return nil, err
			}
			if foreign {
				return reject(ReasonRunUnavailable), nil
			}
			owner = item.ActorID
		case err != nil:
			return nil, err
		}
		c.owners[ev.RunID] = owner
		var n int
		if err := c.tx.QueryRow(ctx, `SELECT count(*) FROM experience_events WHERE workspace_id=$1 AND run_id=$2`,
			c.in.WorkspaceID, ev.RunID).Scan(&n); err != nil {
			return nil, err
		}
		c.runCount[ev.RunID] = n
	}
	if owner != item.ActorID {
		return reject(ReasonRunUnavailable), nil
	}
	if ev.TraceID != "" {
		var foreign bool
		if err := c.tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM experience_events WHERE workspace_id=$1 AND trace_id=$2 AND actor_id<>$3)`,
			c.in.WorkspaceID, ev.TraceID, item.ActorID).Scan(&foreign); err != nil {
			return nil, err
		}
		if foreign {
			return reject(ReasonTraceUnavailable), nil
		}
	}
	if limit := c.in.Limits.MaxEventsPerRun; limit > 0 && c.runCount[ev.RunID] >= limit {
		return reject(ReasonRunLimit), nil
	}
	return nil, nil
}

func (c *commit) rejectItem(ctx context.Context, item Item, rej *RejectError) (Receipt, error) {
	id := uuid.NewString()
	if _, err := c.tx.Exec(ctx, `INSERT INTO ingestion_receipts
		(workspace_id,id,batch_id,position,actor_id,status,reason_code,received_at,expires_at)
		VALUES ($1,$2,$3,$4,$5,'rejected',$6,$7,$8)`,
		c.in.WorkspaceID, id, c.in.BatchID, item.Index, item.ActorID, rej.Code, c.received, c.received.Add(c.receipts)); err != nil {
		return Receipt{}, fmt.Errorf("insert rejected receipt: %w", err)
	}
	c.rejected++
	if len(rej.Rules) > 0 {
		if c.secrets == nil {
			c.secrets = map[string]bool{}
		}
		for _, rule := range rej.Rules {
			c.secrets[rule] = true
		}
	}
	// The client event ID of a rejected event is echoed back to the sender only
	// when it is a valid identifier; it is not stored.
	return Receipt{Index: item.Index, ReceiptID: id, Status: StatusRejected, Reason: rej.Code}, nil
}

func (c *commit) accept(ctx context.Context, item Item) (Receipt, error) {
	ev := item.Decoded.Event
	// Event IDs are time-ordered so (received_at, id) is also arrival order
	// within a batch. Batches are serialised, so the order holds across them.
	eventID, err := uuid.NewV7()
	if err != nil {
		return Receipt{}, fmt.Errorf("new event id: %w", err)
	}
	id, receiptID := eventID.String(), uuid.NewString()
	attrs, err := json.Marshal(ev.Attributes)
	if err != nil {
		return Receipt{}, fmt.Errorf("marshal event attributes: %w", err)
	}
	expires := c.received.Add(c.content)
	if _, err := c.tx.Exec(ctx, `INSERT INTO experience_events (
		workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,occurred_at,received_at,source,operator_actor,
		trace_id,span_id,parent_span_id,task_kind,tool_name,outcome,duration_ms,input_tokens,output_tokens,error_code,correction_text,
		attributes,payload_digest,expires_at,flag_reason)
		VALUES ($1,$2,$3,$4,$5,1,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)`,
		c.in.WorkspaceID, id, item.ActorID, ev.ClientEventID, ev.RunID, string(ev.Type), ev.Sequence, ev.OccurredAt, c.received,
		string(c.in.Source), nullable(c.in.OperatorActor), nullable(ev.TraceID), nullable(ev.SpanID), nullable(ev.ParentSpanID),
		nullable(ev.TaskKind), nullable(ev.ToolName), nullable(string(ev.Outcome)), ev.DurationMS, ev.InputTokens, ev.OutputTokens,
		nullable(ev.ErrorCode), nullable(ev.CorrectionText), attrs, item.Decoded.Digest, expires, nullable(string(ev.FlagReason))); err != nil {
		return Receipt{}, fmt.Errorf("insert experience event: %w", err)
	}
	kind := "retrieved"
	if ev.Type == TypeKnowledgeUsed {
		kind = "used"
	}
	for i, ref := range ev.Refs {
		if _, err := c.tx.Exec(ctx, `INSERT INTO experience_knowledge_links
			(workspace_id,event_id,ordinal,actor_id,run_id,link_kind,knowledge_uri,release_sha,observed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
			c.in.WorkspaceID, id, i, item.ActorID, ev.RunID, kind, ref.URI, ref.ReleaseSHA, ev.OccurredAt); err != nil {
			return Receipt{}, fmt.Errorf("insert knowledge link: %w", err)
		}
	}
	reason := ""
	if ev.TextDropped {
		reason = ReasonTextDropped
	}
	if _, err := c.tx.Exec(ctx, `INSERT INTO ingestion_receipts
		(workspace_id,id,batch_id,position,actor_id,client_event_id,event_id,status,reason_code,payload_digest,received_at,expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'accepted',$8,$9,$10,$11)`,
		c.in.WorkspaceID, receiptID, c.in.BatchID, item.Index, item.ActorID, ev.ClientEventID, id, nullable(reason),
		item.Decoded.Digest, c.received, c.received.Add(c.receipts)); err != nil {
		return Receipt{}, fmt.Errorf("insert accepted receipt: %w", err)
	}
	c.owners[ev.RunID] = item.ActorID
	c.runCount[ev.RunID]++
	c.touched[ev.RunID] = item.ActorID
	receipt := Receipt{Index: item.Index, ClientEventID: ev.ClientEventID, ReceiptID: receiptID, EventID: id, Status: StatusAccepted, Reason: reason}
	c.accepted[itemKey{item.ActorID, ev.ClientEventID}] = receipt
	return receipt, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (c *commit) reduceTouched(ctx context.Context) error {
	runs := slices.Sorted(maps.Keys(c.touched))
	for _, run := range runs {
		if err := reduceRun(ctx, c.tx, c.in.WorkspaceID, c.touched[run], run, c.received); err != nil {
			return err
		}
	}
	return nil
}

// audit records reason codes and counts, never payload or matched text.
func (c *commit) audit(ctx context.Context, res Result) error {
	actor := c.in.RateActor
	if c.in.OperatorActor != "" {
		actor = c.in.OperatorActor
	}
	if len(c.secrets) > 0 {
		rules := slices.Sorted(maps.Keys(c.secrets))
		if _, err := audit.Append(ctx, c.tx, c.in.WorkspaceID, audit.Event{
			Actor: actor, Action: "reject-secret", ObjectType: "experience_batch", ObjectID: c.in.BatchID,
			Details: map[string]any{"redacted": true, "rules": rules},
		}); err != nil {
			return err
		}
	}
	if c.in.OperatorActor == "" {
		return nil
	}
	accepted, duplicate, rejected := res.Counts()
	_, err := audit.Append(ctx, c.tx, c.in.WorkspaceID, audit.Event{
		Actor: c.in.OperatorActor, Action: "experience-import", ObjectType: "experience_batch", ObjectID: c.in.BatchID,
		Details: map[string]any{"source": string(c.in.Source), "accepted": accepted, "duplicate": duplicate, "rejected": rejected},
	})
	if err != nil {
		return fmt.Errorf("audit experience import: %w", err)
	}
	return nil
}

const eventColumns = `e.id::text, e.actor_id, e.client_event_id, e.run_id, e.event_type, e.sequence, e.occurred_at, e.received_at,
	e.expires_at, e.source, coalesce(e.operator_actor,''), coalesce(e.trace_id,''), coalesce(e.span_id,''), coalesce(e.parent_span_id,''),
	coalesce(e.task_kind,''), coalesce(e.tool_name,''), coalesce(e.outcome,''), e.duration_ms, e.input_tokens, e.output_tokens,
	coalesce(e.error_code,''), coalesce(e.correction_text,''), e.attributes, e.payload_digest, coalesce(e.flag_reason,'')`

func scanEvent(row pgx.Row, workspace string) (StoredEvent, error) {
	var ev StoredEvent
	var typ, source, outcome, flag string
	var attrs []byte
	err := row.Scan(&ev.ID, &ev.ActorID, &ev.ClientEventID, &ev.RunID, &typ, &ev.Sequence, &ev.OccurredAt, &ev.ReceivedAt,
		&ev.ExpiresAt, &source, &ev.OperatorActor, &ev.TraceID, &ev.SpanID, &ev.ParentSpanID, &ev.TaskKind, &ev.ToolName,
		&outcome, &ev.DurationMS, &ev.InputTokens, &ev.OutputTokens, &ev.ErrorCode, &ev.CorrectionText, &attrs, &ev.PayloadDigest, &flag)
	if err != nil {
		return StoredEvent{}, err
	}
	ev.Type, ev.Source, ev.Outcome, ev.WorkspaceID, ev.FlagReason = EventType(typ), Source(source), Outcome(outcome), workspace, FlagReason(flag)
	ev.OccurredAt, ev.ReceivedAt, ev.ExpiresAt = ev.OccurredAt.UTC(), ev.ReceivedAt.UTC(), ev.ExpiresAt.UTC()
	if err := json.Unmarshal(attrs, &ev.Attributes); err != nil {
		return StoredEvent{}, err
	}
	return ev, nil
}

func loadEvents(ctx context.Context, tx pgx.Tx, workspace, query string, args ...any) ([]StoredEvent, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load experience events: %w", err)
	}
	defer rows.Close()
	var out []StoredEvent
	for rows.Next() {
		ev, err := scanEvent(rows, workspace)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// attachRefs fills Refs from the link rows, keeping stored ordinal order.
func attachRefs(ctx context.Context, tx pgx.Tx, workspace string, events []StoredEvent, where string, args ...any) error {
	rows, err := tx.Query(ctx, `SELECT l.event_id::text, l.knowledge_uri, l.release_sha FROM experience_knowledge_links l
		WHERE l.workspace_id=$1 AND `+where+` ORDER BY l.event_id, l.ordinal`, append([]any{workspace}, args...)...)
	if err != nil {
		return fmt.Errorf("load knowledge links: %w", err)
	}
	defer rows.Close()
	index := map[string]int{}
	for i, ev := range events {
		index[ev.ID] = i
	}
	for rows.Next() {
		var id string
		var ref KnowledgeRef
		if err := rows.Scan(&id, &ref.URI, &ref.ReleaseSHA); err != nil {
			return err
		}
		if i, ok := index[id]; ok {
			events[i].Refs = append(events[i].Refs, ref)
		}
	}
	return rows.Err()
}

// ReduceRunTx recomputes one run summary from the run's stored events in the
// caller's transaction. Erasure calls it after scrubbing event attributes, so
// the summary holds what a later reduction of the same events would. A run
// with no events left is not written.
func ReduceRunTx(ctx context.Context, tx pgx.Tx, workspace, actor, run string, now time.Time) error {
	return reduceRun(ctx, tx, workspace, actor, run, now)
}

func reduceRun(ctx context.Context, tx pgx.Tx, workspace, actor, run string, now time.Time) error {
	events, err := loadEvents(ctx, tx, workspace, `SELECT `+eventColumns+` FROM experience_events e WHERE e.workspace_id=$1 AND e.run_id=$2 AND e.actor_id=$3`,
		workspace, run, actor)
	if err != nil {
		return err
	}
	if err := attachRefs(ctx, tx, workspace, events, `l.run_id=$2 AND l.actor_id=$3`, run, actor); err != nil {
		return err
	}
	s := Reduce(workspace, actor, run, events, now)
	if len(events) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO experience_run_summaries (
		workspace_id,run_id,actor_id,reducer_version,created_at,updated_at,expires_at,status,complete,missing,outcome,outcome_source,
		reported_outcome,check_ref,task_kind,agent_version,model,tool_config_version,active_revision,started_at,completed_at,
		first_occurred_at,last_occurred_at,first_received_at,last_received_at,duration_ms,event_count,tool_calls,tool_failures,
		corrections,knowledge_retrieved,knowledge_used,knowledge_revisions,input_tokens,output_tokens,completion_conflict,
		start_conflict,sequence_conflicts)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38)
		ON CONFLICT (workspace_id, run_id) DO UPDATE SET
		reducer_version=EXCLUDED.reducer_version, updated_at=EXCLUDED.updated_at, expires_at=EXCLUDED.expires_at, status=EXCLUDED.status,
		complete=EXCLUDED.complete, missing=EXCLUDED.missing, outcome=EXCLUDED.outcome, outcome_source=EXCLUDED.outcome_source,
		reported_outcome=EXCLUDED.reported_outcome, check_ref=EXCLUDED.check_ref, task_kind=EXCLUDED.task_kind,
		agent_version=EXCLUDED.agent_version, model=EXCLUDED.model, tool_config_version=EXCLUDED.tool_config_version,
		active_revision=EXCLUDED.active_revision, started_at=EXCLUDED.started_at, completed_at=EXCLUDED.completed_at,
		first_occurred_at=EXCLUDED.first_occurred_at, last_occurred_at=EXCLUDED.last_occurred_at,
		first_received_at=EXCLUDED.first_received_at, last_received_at=EXCLUDED.last_received_at, duration_ms=EXCLUDED.duration_ms,
		event_count=EXCLUDED.event_count, tool_calls=EXCLUDED.tool_calls, tool_failures=EXCLUDED.tool_failures,
		corrections=EXCLUDED.corrections, knowledge_retrieved=EXCLUDED.knowledge_retrieved, knowledge_used=EXCLUDED.knowledge_used,
		knowledge_revisions=EXCLUDED.knowledge_revisions, input_tokens=EXCLUDED.input_tokens, output_tokens=EXCLUDED.output_tokens,
		completion_conflict=EXCLUDED.completion_conflict, start_conflict=EXCLUDED.start_conflict,
		sequence_conflicts=EXCLUDED.sequence_conflicts
		WHERE experience_run_summaries.actor_id = EXCLUDED.actor_id`,
		workspace, run, actor, s.ReducerVersion, now, now, s.ExpiresAt, s.Status, s.Complete, nonNil(s.Missing), string(s.Outcome),
		string(s.OutcomeSource), string(s.ReportedOutcome), nullable(s.CheckRef), nullable(s.TaskKind), s.AgentVersion, s.Model,
		s.ToolConfigVersion, s.ActiveRevision, s.StartedAt, s.CompletedAt, s.FirstOccurredAt, s.LastOccurredAt, s.FirstReceivedAt,
		s.LastReceivedAt, s.DurationMS, s.EventCount, s.ToolCalls, s.ToolFailures, s.Corrections, s.KnowledgeRetrieved,
		s.KnowledgeUsed, nonNil(s.KnowledgeRevisions), s.InputTokens, s.OutputTokens, s.CompletionConflict, s.StartConflict,
		s.SequenceConflicts)
	return err
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// Cursor is an opaque position. Events use (received_at, id) and run summaries
// use (created_at, run_id).
type Cursor struct {
	At time.Time
	ID string
}

// IsZero reports whether the cursor starts from the beginning.
func (c Cursor) IsZero() bool { return c.At.IsZero() && c.ID == "" }

// String encodes the cursor as "<unix-micro>.<id>".
func (c Cursor) String() string {
	if c.IsZero() {
		return ""
	}
	return strconv.FormatInt(c.At.UnixMicro(), 10) + "." + c.ID
}

// maxCursorMicro is the end of the year 9999. PostgreSQL refuses a time far
// outside that range, which would answer a bad cursor as a store failure.
const maxCursorMicro = 253402300799999999

// ParseCursor decodes Cursor.String output. It refuses anything PostgreSQL
// could not take as a time and a text value.
func ParseCursor(s string) (Cursor, error) {
	if s == "" {
		return Cursor{}, nil
	}
	micro, id, ok := strings.Cut(s, ".")
	n, err := strconv.ParseInt(micro, 10, 64)
	if !ok || err != nil || n < 0 || n > maxCursorMicro || id == "" || len(id) > 128 || !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
		return Cursor{}, ErrBatchInvalid
	}
	return Cursor{At: time.UnixMicro(n).UTC(), ID: id}, nil
}

// EventCursor returns the position of ev.
func EventCursor(ev StoredEvent) Cursor { return Cursor{At: ev.ReceivedAt, ID: ev.ID} }

func clampLimit(limit int) int {
	if limit <= 0 || limit > 100 {
		return 100
	}
	return limit
}

// EventFilter narrows ListEvents. Empty fields match everything.
type EventFilter struct {
	RunID   string
	ActorID string
}

// ListEvents returns events after the cursor in (received_at, id) order, at
// most 100 per page. It is the consumer interface for learning discovery and later specs.
// Consumers must de-duplicate by event ID and must treat CorrectionText as
// untrusted data that is not evidence.
func (s Store) ListEvents(ctx context.Context, workspace string, after Cursor, limit int, f EventFilter) ([]StoredEvent, error) {
	var out []StoredEvent
	at, id := cursorArgs(after)
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadEvents(ctx, tx, workspace, `SELECT `+eventColumns+` FROM experience_events e
			WHERE e.workspace_id=$1 AND (e.received_at, e.id) > ($2, $3::uuid)
			  AND ($4='' OR e.run_id=$4) AND ($5='' OR e.actor_id=$5)
			ORDER BY e.received_at, e.id LIMIT $6`, workspace, at, id, f.RunID, f.ActorID, clampLimit(limit))
		if err != nil || len(out) == 0 {
			return err
		}
		ids := make([]string, len(out))
		for i, ev := range out {
			ids[i] = ev.ID
		}
		return attachRefs(ctx, tx, workspace, out, `l.event_id = ANY($2::uuid[])`, ids)
	})
	if err != nil {
		return out, fmt.Errorf("list experience events: %w", err)
	}
	return out, nil
}

func cursorArgs(c Cursor) (time.Time, string) {
	if c.IsZero() {
		return time.Unix(0, 0).UTC(), uuid.Nil.String()
	}
	return c.At.UTC(), c.ID
}

// Link is an observed knowledge reference. Provenance is always "observed".
type Link struct {
	EventID    string    `json:"event_id"`
	RunID      string    `json:"run_id"`
	ActorID    string    `json:"actor_id"`
	Kind       string    `json:"kind"`
	URI        string    `json:"uri"`
	ReleaseSHA string    `json:"release_sha"`
	Provenance string    `json:"provenance"`
	ObservedAt time.Time `json:"observed_at"`
}

// LinkFilter narrows ListLinks. Empty fields match everything.
type LinkFilter struct {
	RunID      string
	URI        string
	ReleaseSHA string
	// ObservedUntil, when set, keeps only links observed at or before it.
	ObservedUntil time.Time
}

// ListLinks returns observed knowledge links, newest first, at most 100.
func (s Store) ListLinks(ctx context.Context, workspace string, f LinkFilter, limit int) ([]Link, error) {
	var out []Link
	var until *time.Time
	if !f.ObservedUntil.IsZero() {
		u := f.ObservedUntil.UTC()
		until = &u
	}
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT event_id::text, run_id, actor_id, link_kind, knowledge_uri, release_sha, provenance, observed_at
			FROM experience_knowledge_links
			WHERE workspace_id=$1 AND ($2='' OR run_id=$2) AND ($3='' OR knowledge_uri=$3) AND ($4='' OR release_sha=$4)
			  AND ($6::timestamptz IS NULL OR observed_at <= $6)
			ORDER BY observed_at DESC, event_id, ordinal LIMIT $5`, workspace, f.RunID, f.URI, f.ReleaseSHA, clampLimit(limit), until)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l Link
			if err := rows.Scan(&l.EventID, &l.RunID, &l.ActorID, &l.Kind, &l.URI, &l.ReleaseSHA, &l.Provenance, &l.ObservedAt); err != nil {
				return err
			}
			l.ObservedAt = l.ObservedAt.UTC()
			out = append(out, l)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("list knowledge links: %w", err)
	}
	return out, nil
}

const summaryColumns = `run_id, actor_id, reducer_version, created_at, updated_at, expires_at, status, complete, missing, outcome,
	outcome_source, reported_outcome, coalesce(check_ref,''), coalesce(task_kind,''), agent_version, model, tool_config_version,
	active_revision, started_at, completed_at, first_occurred_at, last_occurred_at, first_received_at, last_received_at, duration_ms,
	event_count, tool_calls, tool_failures, corrections, knowledge_retrieved, knowledge_used, knowledge_revisions, input_tokens,
	output_tokens, completion_conflict, start_conflict, sequence_conflicts`

func scanSummary(row pgx.Row, workspace string) (Summary, error) {
	var s Summary
	var outcome, source, reported string
	err := row.Scan(&s.RunID, &s.ActorID, &s.ReducerVersion, &s.CreatedAt, &s.UpdatedAt, &s.ExpiresAt, &s.Status, &s.Complete,
		&s.Missing, &outcome, &source, &reported, &s.CheckRef, &s.TaskKind, &s.AgentVersion, &s.Model, &s.ToolConfigVersion,
		&s.ActiveRevision, &s.StartedAt, &s.CompletedAt, &s.FirstOccurredAt, &s.LastOccurredAt, &s.FirstReceivedAt,
		&s.LastReceivedAt, &s.DurationMS, &s.EventCount, &s.ToolCalls, &s.ToolFailures, &s.Corrections, &s.KnowledgeRetrieved,
		&s.KnowledgeUsed, &s.KnowledgeRevisions, &s.InputTokens, &s.OutputTokens, &s.CompletionConflict, &s.StartConflict,
		&s.SequenceConflicts)
	if err != nil {
		return Summary{}, err
	}
	s.WorkspaceID, s.Outcome, s.OutcomeSource, s.ReportedOutcome = workspace, Outcome(outcome), OutcomeSource(source), Outcome(reported)
	for _, t := range []*time.Time{&s.CreatedAt, &s.UpdatedAt, &s.ExpiresAt, &s.FirstOccurredAt, &s.LastOccurredAt, &s.FirstReceivedAt, &s.LastReceivedAt} {
		*t = t.UTC()
	}
	for _, t := range []**time.Time{&s.StartedAt, &s.CompletedAt} {
		if *t != nil {
			u := (**t).UTC()
			*t = &u
		}
	}
	if len(s.Missing) == 0 {
		s.Missing = nil
	}
	if len(s.KnowledgeRevisions) == 0 {
		s.KnowledgeRevisions = nil
	}
	return s, nil
}

// GetRun reads one run summary. A non-empty actor restricts the read to that
// owner; another actor's run is indistinguishable from a missing one.
func (s Store) GetRun(ctx context.Context, workspace, runID, actor string) (Summary, error) {
	var out Summary
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = scanSummary(tx.QueryRow(ctx, `SELECT `+summaryColumns+` FROM experience_run_summaries
			WHERE workspace_id=$1 AND run_id=$2 AND ($3='' OR actor_id=$3)`, workspace, runID, actor), workspace)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, ErrNotFound
	}
	if err != nil {
		return out, fmt.Errorf("get run summary: %w", err)
	}
	return out, nil
}

// ListRuns pages run summaries by (created_at, run_id), at most 100 per page.
// A non-empty actor restricts the list to that owner.
func (s Store) ListRuns(ctx context.Context, workspace, actor string, after Cursor, limit int) ([]Summary, error) {
	var out []Summary
	at, id := cursorArgs(after)
	if after.IsZero() {
		id = ""
	}
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+summaryColumns+` FROM experience_run_summaries
			WHERE workspace_id=$1 AND (created_at, run_id) > ($2, $3) AND ($4='' OR actor_id=$4)
			ORDER BY created_at, run_id LIMIT $5`, workspace, at, id, actor, clampLimit(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			sum, err := scanSummary(rows, workspace)
			if err != nil {
				return err
			}
			out = append(out, sum)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("list run summaries: %w", err)
	}
	return out, nil
}

// RunCursor returns the position of a summary for ListRuns.
func RunCursor(s Summary) Cursor { return Cursor{At: s.CreatedAt, ID: s.RunID} }

// Stats are low-cardinality operational counters derived from stored rows.
type Stats struct {
	Events             int64            `json:"events"`
	Runs               int64            `json:"runs"`
	RunsByOutcome      map[string]int64 `json:"runs_by_outcome"`
	RunsIncomplete     int64            `json:"runs_incomplete"`
	RunsConflicted     int64            `json:"runs_conflicted"`
	ReceiptsAccepted   int64            `json:"receipts_accepted"`
	ReceiptsRejected   int64            `json:"receipts_rejected"`
	MaxIngestLagMillis int64            `json:"max_ingest_lag_ms"`
}

// Stats reports counts and the worst client-to-server delay over the last
// hour of receipts. Unknown outcome coverage is visible in RunsByOutcome.
func (s Store) Stats(ctx context.Context, workspace string, now time.Time) (Stats, error) {
	st := Stats{RunsByOutcome: map[string]int64{"success": 0, "failure": 0, "cancelled": 0, "unknown": 0}}
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM experience_events WHERE workspace_id=$1`, workspace).Scan(&st.Events); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE NOT complete),
			count(*) FILTER (WHERE completion_conflict OR start_conflict OR sequence_conflicts > 0)
			FROM experience_run_summaries WHERE workspace_id=$1`, workspace).Scan(&st.Runs, &st.RunsIncomplete, &st.RunsConflicted); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT outcome, count(*) FROM experience_run_summaries WHERE workspace_id=$1 GROUP BY outcome`, workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var outcome string
			var n int64
			if err := rows.Scan(&outcome, &n); err != nil {
				return err
			}
			st.RunsByOutcome[outcome] = n
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='accepted'), count(*) FILTER (WHERE status='rejected')
			FROM ingestion_receipts WHERE workspace_id=$1`, workspace).Scan(&st.ReceiptsAccepted, &st.ReceiptsRejected); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT coalesce(max(extract(epoch FROM (received_at - occurred_at)) * 1000), 0)::bigint
			FROM experience_events WHERE workspace_id=$1 AND received_at > $2`, workspace, now.Add(-time.Hour)).Scan(&st.MaxIngestLagMillis)
	})
	if err != nil {
		return st, fmt.Errorf("experience stats: %w", err)
	}
	return st, nil
}

// Backlog is the unread tail of the event stream after a consumer checkpoint.
type Backlog struct {
	Events         int64      `json:"events"`
	OldestReceived *time.Time `json:"oldest_received_at,omitempty"`
}

// Backlog counts events a consumer has not yet read past its checkpoint.
func (s Store) Backlog(ctx context.Context, workspace string, after Cursor) (Backlog, error) {
	var b Backlog
	at, id := cursorArgs(after)
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*), min(received_at) FROM experience_events
			WHERE workspace_id=$1 AND (received_at, id) > ($2, $3::uuid)`, workspace, at, id).Scan(&b.Events, &b.OldestReceived)
	})
	if b.OldestReceived != nil {
		u := b.OldestReceived.UTC()
		b.OldestReceived = &u
	}
	if err != nil {
		return b, fmt.Errorf("experience backlog: %w", err)
	}
	return b, nil
}
