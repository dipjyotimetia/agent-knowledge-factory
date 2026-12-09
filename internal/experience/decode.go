package experience

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// Stable reason codes. They never contain input text.
const (
	ReasonMalformed          = "malformed_json"
	ReasonUnknownField       = "unknown_field"
	ReasonInvalidField       = "invalid_field"
	ReasonMissingField       = "missing_field"
	ReasonUnsupportedVersion = "unsupported_schema_version"
	ReasonTimestampFuture    = "timestamp_future"
	ReasonTimestampExpired   = "timestamp_expired"
	ReasonSecretDetected     = "secret_detected"
	ReasonTextTooLong        = "text_too_long"
	ReasonRunUnavailable     = "run_not_available"
	ReasonTraceUnavailable   = "trace_not_available"
	ReasonRunLimit           = "run_event_limit"
	ReasonOwnerUnmapped      = "run_owner_unmapped"
	// ReasonTextDropped annotates an accepted event whose correction text was
	// not stored because the deployment has not opted in.
	ReasonTextDropped = "correction_text_dropped"
)

// Batch-level errors. A batch error persists nothing.
var (
	ErrDisabled      = errors.New("experience ingestion is disabled")
	ErrUnavailable   = errors.New("experience ingestion is unavailable")
	ErrActorRequired = errors.New("a stable actor identity is required")
	ErrBatchInvalid  = errors.New("invalid experience batch")
	ErrTooLarge      = errors.New("experience batch is too large")
	ErrTooMany       = errors.New("too many events in batch")
	ErrRateLimited   = errors.New("experience rate limit exceeded")
	ErrConflict      = errors.New("idempotency key reused with a different payload")
	ErrNotFound      = errors.New("experience run not found")
)

// RejectError is a per-event rejection with a stable code. Rules names secret
// rules that matched; it never holds matched text.
type RejectError struct {
	Code  string
	Rules []string
}

// Error returns the rejection code.
func (e *RejectError) Error() string { return "experience event rejected: " + e.Code }

func reject(code string) *RejectError { return &RejectError{Code: code} }

// Limits are the validation and quota bounds.
type Limits struct {
	MaxBatchBytes       int64
	MaxEventsPerBatch   int
	AllowCorrectionText bool
	RatePerMinute       int
	MaxEventsPerRun     int
	ClockSkew           time.Duration
	// RetentionDays and ReceiptRetentionDays are zero to use the workspace window.
	RetentionDays        int
	ReceiptRetentionDays int
}

// DefaultLimits are the documented defaults.
func DefaultLimits() Limits {
	return Limits{MaxBatchBytes: 1 << 20, MaxEventsPerBatch: 100, RatePerMinute: 100, MaxEventsPerRun: 5000, ClockSkew: 5 * time.Minute}
}

// LimitsFrom applies configuration over the defaults. Batch limits can be
// lowered but never raised above the hard ceilings of 1 MiB and 100 events.
func LimitsFrom(cfg config.Experience) Limits {
	lim := DefaultLimits()
	if cfg.MaxBatchBytes > 0 && int64(cfg.MaxBatchBytes) < lim.MaxBatchBytes {
		lim.MaxBatchBytes = int64(cfg.MaxBatchBytes)
	}
	if cfg.MaxEventsPerBatch > 0 && cfg.MaxEventsPerBatch < lim.MaxEventsPerBatch {
		lim.MaxEventsPerBatch = cfg.MaxEventsPerBatch
	}
	if cfg.RateEventsPerMinute > 0 {
		lim.RatePerMinute = cfg.RateEventsPerMinute
	}
	if cfg.MaxEventsPerRun > 0 {
		lim.MaxEventsPerRun = cfg.MaxEventsPerRun
	}
	if d, err := time.ParseDuration(cfg.ClockSkew); err == nil && cfg.ClockSkew != "" {
		lim.ClockSkew = d
	}
	lim.AllowCorrectionText = cfg.AllowCorrectionText
	lim.RetentionDays, lim.ReceiptRetentionDays = cfg.RetentionDays, cfg.ReceiptRetentionDays
	return lim
}

const maxDepth = 6

// checkStructure rejects duplicate object keys and excessive nesting before
// any value is interpreted, so the first duplicate cannot hide behind the last.
func checkStructure(raw []byte) error { return checkStructureDepth(raw, maxDepth) }

func checkStructureDepth(raw []byte, limit int) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := walk(d, 0, limit); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

func walk(d *json.Decoder, depth, limit int) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if depth >= limit {
		return errors.New("too deep")
	}
	switch delim {
	case '{':
		seen := map[string]struct{}{}
		for d.More() {
			keyTok, err := d.Token()
			if err != nil {
				return err
			}
			key, _ := keyTok.(string)
			if _, dup := seen[key]; dup {
				return errors.New("duplicate key")
			}
			seen[key] = struct{}{}
			if err := walk(d, depth+1, limit); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := walk(d, depth+1, limit); err != nil {
				return err
			}
		}
	}
	_, err = d.Token()
	return err
}

// Batch is a decoded batch envelope whose events are still raw.
type Batch struct {
	Events []json.RawMessage
}

// DecodeBatch parses {"schema_version":1,"events":[...]}. Size is checked
// before any decoding. A malformed envelope, an unknown top-level field, a
// duplicate key, an unsupported batch version or a count over the limit
// invalidates the whole batch.
func DecodeBatch(raw []byte, lim Limits) (Batch, error) {
	if int64(len(raw)) > lim.MaxBatchBytes {
		return Batch{}, ErrTooLarge
	}
	if !utf8.Valid(raw) || checkStructure(raw) != nil {
		return Batch{}, ErrBatchInvalid
	}
	var wire struct {
		SchemaVersion *int64            `json:"schema_version"`
		Events        []json.RawMessage `json:"events"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&wire); err != nil || wire.SchemaVersion == nil || *wire.SchemaVersion != SchemaVersion {
		return Batch{}, ErrBatchInvalid
	}
	if len(wire.Events) == 0 {
		return Batch{}, ErrBatchInvalid
	}
	if len(wire.Events) > lim.MaxEventsPerBatch {
		return Batch{}, ErrTooMany
	}
	return Batch{Events: wire.Events}, nil
}

// Decoded is a validated event with its idempotency digest.
type Decoded struct {
	Event  Event
	Digest string
}

// DecodeEvent applies version dispatch, strict decoding, validation and
// sanitisation to one event. now is the receive clock; occurred_at later than
// now plus the configured skew is rejected.
func DecodeEvent(raw []byte, now time.Time, lim Limits) (Decoded, *RejectError) {
	if !utf8.Valid(raw) || checkStructure(raw) != nil {
		return Decoded{}, reject(ReasonMalformed)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return Decoded{}, reject(ReasonMalformed)
	}
	version, ok := probe["schema_version"]
	if !ok {
		return Decoded{}, reject(ReasonMissingField)
	}
	n, err := strconv.ParseInt(string(version), 10, 64)
	if err != nil {
		return Decoded{}, reject(ReasonInvalidField)
	}
	switch n {
	case SchemaVersion:
		return decodeV1(raw, now, lim)
	default:
		return Decoded{}, reject(ReasonUnsupportedVersion)
	}
}

func decodeV1(raw []byte, now time.Time, lim Limits) (Decoded, *RejectError) {
	var env Envelope
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&env); err != nil {
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &typeErr):
			return Decoded{}, reject(ReasonInvalidField)
		case strings.HasPrefix(err.Error(), "json: unknown field"):
			return Decoded{}, reject(ReasonUnknownField)
		default:
			return Decoded{}, reject(ReasonMalformed)
		}
	}
	event, rej := validateV1(env, now, lim)
	if rej != nil {
		return Decoded{}, rej
	}
	digest := Digest(event)
	if event.CorrectionText != "" && !lim.AllowCorrectionText {
		event.CorrectionText, event.TextDropped = "", true
	}
	return Decoded{Event: event, Digest: digest}, nil
}

func validateV1(env Envelope, now time.Time, lim Limits) (Event, *RejectError) {
	if env.Sequence == nil || env.ClientEventID == "" || env.RunID == "" || env.EventType == "" || env.OccurredAt == "" {
		return Event{}, reject(ReasonMissingField)
	}
	if rules := stringRules(env); len(rules) > 0 {
		return Event{}, &RejectError{Code: ReasonSecretDetected, Rules: rules}
	}
	if !idPattern.MatchString(env.ClientEventID) || !idPattern.MatchString(env.RunID) || !env.EventType.Valid() ||
		*env.Sequence < 0 || *env.Sequence > 1_000_000_000 {
		return Event{}, reject(ReasonInvalidField)
	}
	occurred, err := time.Parse(time.RFC3339Nano, env.OccurredAt)
	if err != nil || !strings.HasSuffix(env.OccurredAt, "Z") {
		return Event{}, reject(ReasonInvalidField)
	}
	if occurred.After(now.Add(lim.ClockSkew)) {
		return Event{}, reject(ReasonTimestampFuture)
	}
	ev := Event{
		ClientEventID: env.ClientEventID, RunID: env.RunID, Type: env.EventType, OccurredAt: occurred.UTC(),
		Sequence: *env.Sequence, TraceID: env.TraceID, SpanID: env.SpanID, ParentSpanID: env.ParentSpanID,
		TaskKind: env.TaskKind, ToolName: env.ToolName, Outcome: env.Outcome, DurationMS: env.DurationMS,
		InputTokens: env.InputTokens, OutputTokens: env.OutputTokens, ErrorCode: env.ErrorCode, FlagReason: env.FlagReason,
	}
	if env.Attributes != nil {
		ev.Attributes = *env.Attributes
	}
	if rej := validateShape(&ev, env); rej != nil {
		return Event{}, rej
	}
	if env.CorrectionText != "" {
		text, rules, rej := sanitiseText(env.CorrectionText)
		if rej != nil {
			rej.Rules = rules
			return Event{}, rej
		}
		ev.CorrectionText = text
	}
	return ev, nil
}

// stringRules scans every client-supplied string. Identifier patterns would
// otherwise pass an access key that happens to be alphanumeric.
func stringRules(env Envelope) []string {
	fields := []string{env.ClientEventID, env.RunID, env.TraceID, env.SpanID, env.ParentSpanID, env.TaskKind,
		env.ToolName, env.ErrorCode, env.CorrectionText}
	for _, ref := range env.KnowledgeRefs {
		fields = append(fields, ref.URI, ref.ReleaseSHA)
	}
	if a := env.Attributes; a != nil {
		fields = append(fields, a.AgentVersion, a.Model, a.ToolConfigVersion, a.ActiveRevision, a.CheckRef)
	}
	seen := map[string]bool{}
	var rules []string
	for _, field := range fields {
		for _, rule := range secretFindings(field) {
			if !seen[rule] {
				seen[rule] = true
				rules = append(rules, rule)
			}
		}
	}
	return rules
}

func validateShape(ev *Event, env Envelope) *RejectError {
	invalid := reject(ReasonInvalidField)
	if ev.TraceID != "" && (!traceIDPattern.MatchString(ev.TraceID) || allZero(ev.TraceID)) {
		return invalid
	}
	for _, id := range []string{ev.SpanID, ev.ParentSpanID} {
		if id != "" && (!spanIDPattern.MatchString(id) || allZero(id)) {
			return invalid
		}
	}
	if ev.ParentSpanID != "" && ev.SpanID == "" {
		return invalid
	}
	if ev.TaskKind != "" && !idPattern.MatchString(ev.TaskKind) {
		return invalid
	}
	for _, n := range []*int64{ev.DurationMS, ev.InputTokens, ev.OutputTokens} {
		if n != nil && (*n < 0 || *n > 1_000_000_000_000) {
			return invalid
		}
	}
	if ev.ErrorCode != "" && !errorCodeFormat.MatchString(ev.ErrorCode) {
		return invalid
	}
	if ev.Outcome != "" && !ev.Outcome.Valid() {
		return invalid
	}
	refs, err := cleanRefs(env.KnowledgeRefs)
	if err != nil {
		return invalid
	}
	ev.Refs = refs
	a := ev.Attributes
	for _, v := range []string{a.AgentVersion, a.Model, a.ToolConfigVersion} {
		if v != "" && !versionPattern.MatchString(v) {
			return invalid
		}
	}
	if a.ActiveRevision != "" && a.ActiveRevision != Unknown && !shaPattern.MatchString(a.ActiveRevision) {
		return invalid
	}
	if a.CheckRef != "" && !idPattern.MatchString(a.CheckRef) {
		return invalid
	}
	if (a.CheckRef == "") != (a.CheckOutcome == "") || (a.CheckOutcome != "" && !a.CheckOutcome.Valid()) {
		return invalid
	}
	for _, n := range []*int64{a.TurnCount, a.RetryCount} {
		if n != nil && (*n < 0 || *n > 1_000_000) {
			return invalid
		}
	}
	return typeRules(ev, env)
}

// typeRules keeps each field on the event types where it has a meaning, so
// the same fact cannot be smuggled in under a different type.
func typeRules(ev *Event, env Envelope) *RejectError {
	invalid := reject(ReasonInvalidField)
	a := ev.Attributes
	is := func(types ...EventType) bool {
		return slices.Contains(types, ev.Type)
	}
	switch {
	case (len(ev.Refs) > 0) != is(TypeKnowledgeRetrieved, TypeKnowledgeUsed):
		return invalid
	case ev.ToolName != "" != is(TypeToolCompleted):
		return invalid
	case env.CorrectionText != "" && !is(TypeHumanCorrected):
		return invalid
	case ev.FlagReason != "" && !is(TypeHumanFlagged):
		return invalid
	case ev.Outcome != "" && !is(TypeToolCompleted, TypeRunCompleted):
		return invalid
	case (ev.ErrorCode != "" || ev.DurationMS != nil || ev.InputTokens != nil || ev.OutputTokens != nil) &&
		!is(TypeToolCompleted, TypeRunCompleted):
		return invalid
	case (a.AgentVersion != "" || a.Model != "" || a.ToolConfigVersion != "" || a.ActiveRevision != "") && !is(TypeRunStarted):
		return invalid
	case (a.CheckRef != "" || a.CheckOutcome != "") && !is(TypeRunCompleted):
		return invalid
	case a.TurnCount != nil && !is(TypeRunStarted, TypeRunCompleted):
		return invalid
	case a.RetryCount != nil && !is(TypeToolCompleted):
		return invalid
	}
	if is(TypeToolCompleted) && !idPattern.MatchString(ev.ToolName) {
		return invalid
	}
	if is(TypeHumanFlagged) {
		if ev.FlagReason == "" {
			return reject(ReasonMissingField)
		}
		if !ev.FlagReason.Valid() {
			return invalid
		}
	}
	if is(TypeToolCompleted, TypeRunCompleted) && ev.Outcome == "" {
		ev.Outcome = OutcomeUnknown
	}
	return nil
}

func cleanRefs(in []KnowledgeRef) ([]KnowledgeRef, error) {
	if len(in) > MaxRefs {
		return nil, errors.New("too many references")
	}
	var out []KnowledgeRef
	seen := map[KnowledgeRef]bool{}
	for _, ref := range in {
		if !uriPattern.MatchString(ref.URI) || (ref.ReleaseSHA != Unknown && !shaPattern.MatchString(ref.ReleaseSHA)) || seen[ref] {
			return nil, errors.New("invalid reference")
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out, nil
}

func allZero(s string) bool { return strings.Trim(s, "0") == "" }

// canonicalEvent is the digest input. Fields are fixed-order and omit
// server-assigned values, so a retry with the same content has the same digest.
type canonicalEvent struct {
	Version        int            `json:"v"`
	ClientEventID  string         `json:"client_event_id"`
	RunID          string         `json:"run_id"`
	Type           EventType      `json:"event_type"`
	OccurredAt     string         `json:"occurred_at"`
	Sequence       int64          `json:"sequence"`
	TraceID        string         `json:"trace_id"`
	SpanID         string         `json:"span_id"`
	ParentSpanID   string         `json:"parent_span_id"`
	TaskKind       string         `json:"task_kind"`
	Refs           []KnowledgeRef `json:"knowledge_refs"`
	ToolName       string         `json:"tool_name"`
	Outcome        Outcome        `json:"outcome"`
	DurationMS     *int64         `json:"duration_ms"`
	InputTokens    *int64         `json:"input_tokens"`
	OutputTokens   *int64         `json:"output_tokens"`
	ErrorCode      string         `json:"error_code"`
	CorrectionText string         `json:"correction_text"`
	// FlagReason is omitted when empty, so the digest of every event type that
	// existed before human.flagged is unchanged.
	FlagReason FlagReason `json:"flag_reason,omitempty"`
	Attributes Attributes `json:"attributes"`
}

// Digest is the SHA-256 of the canonical sanitised event. A digest is not
// anonymous: low-entropy content can be confirmed by guessing.
func Digest(ev Event) string {
	refs := ev.Refs
	if refs == nil {
		refs = []KnowledgeRef{}
	}
	raw, _ := json.Marshal(canonicalEvent{
		Version: SchemaVersion, ClientEventID: ev.ClientEventID, RunID: ev.RunID, Type: ev.Type,
		OccurredAt: ev.OccurredAt.UTC().Format(time.RFC3339Nano), Sequence: ev.Sequence, TraceID: ev.TraceID,
		SpanID: ev.SpanID, ParentSpanID: ev.ParentSpanID, TaskKind: ev.TaskKind, Refs: refs, ToolName: ev.ToolName,
		Outcome: ev.Outcome, DurationMS: ev.DurationMS, InputTokens: ev.InputTokens, OutputTokens: ev.OutputTokens,
		ErrorCode: ev.ErrorCode, CorrectionText: ev.CorrectionText, FlagReason: ev.FlagReason, Attributes: ev.Attributes,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
