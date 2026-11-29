package experience

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
)

// Pinned OpenTelemetry GenAI convention mapping (docs/security.md, "Experience
// ingestion"). The adapter reads OTLP/JSON trace exports and keeps correlation
// only. Prompt, completion and tool argument attributes are never read; they
// are counted as unsupported. The adapter performs no I/O.
//
//	gen_ai.operation.name = invoke_agent  -> run.started + run.completed
//	gen_ai.operation.name = execute_tool  -> tool.completed (gen_ai.tool.name)
//	gen_ai.operation.name = retrieval     -> knowledge.retrieved
//	  + akf.knowledge.used=true           -> knowledge.used
//	any other operation (chat, embeddings, ...) -> unsupported span, counted
//
// Span status maps ERROR to failure, OK to success and UNSET to unknown. An
// explicit akf.outcome attribute overrides the status. Nothing is inferred
// from the absence of an error.
const (
	attrOperation   = "gen_ai.operation.name"
	attrToolName    = "gen_ai.tool.name"
	attrConv        = "gen_ai.conversation.id"
	attrRunID       = "akf.run.id"
	attrTaskKind    = "akf.task.kind"
	attrToolConfig  = "akf.tool_config.version"
	attrActiveRev   = "akf.knowledge.active_revision"
	attrURIs        = "akf.knowledge.uris"
	attrReleaseSHA  = "akf.knowledge.release_sha"
	attrUsed        = "akf.knowledge.used"
	attrOutcome     = "akf.outcome"
	attrCheckRef    = "akf.check.ref"
	attrCheckResult = "akf.check.outcome"
	maxOTelSpans    = 5000
)

// OTelReport counts what the adapter did. Unsupported content is counted, never
// copied.
type OTelReport struct {
	Spans                int `json:"spans"`
	MappedSpans          int `json:"mapped_spans"`
	UnsupportedSpans     int `json:"unsupported_spans"`
	UnsupportedAttribute int `json:"unsupported_attributes"`
}

type otlpValue struct {
	StringValue *string         `json:"stringValue"`
	IntValue    json.RawMessage `json:"intValue"`
	BoolValue   *bool           `json:"boolValue"`
	ArrayValue  *struct {
		Values []otlpValue `json:"values"`
	} `json:"arrayValue"`
}

type otlpAttr struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

type otlpSpan struct {
	TraceID      string          `json:"traceId"`
	SpanID       string          `json:"spanId"`
	ParentSpanID string          `json:"parentSpanId"`
	Name         string          `json:"name"`
	Start        json.RawMessage `json:"startTimeUnixNano"`
	End          json.RawMessage `json:"endTimeUnixNano"`
	Attributes   []otlpAttr      `json:"attributes"`
	Status       struct {
		Code json.RawMessage `json:"code"`
	} `json:"status"`
}

type otlpDoc struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []otlpAttr `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Spans []otlpSpan `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

var errOTel = errors.New("invalid otel json document")

type pending struct {
	at    int64 // unix nanos
	phase int
	span  string
	run   string
	env   Envelope
}

// FromOTelJSON converts an OTLP/JSON trace export to native envelopes. The
// output is deterministic for a given input: events are ordered by time,
// phase and span ID, and sequence numbers are assigned per run in that order.
func FromOTelJSON(raw []byte) ([]Envelope, OTelReport, error) {
	var report OTelReport
	if !utf8.Valid(raw) || checkStructureDepth(raw, 24) != nil {
		return nil, report, errOTel
	}
	var doc otlpDoc
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.ResourceSpans) == 0 {
		return nil, report, errOTel
	}
	var all []pending
	for _, rs := range doc.ResourceSpans {
		resource := attrIndex(rs.Resource.Attributes)
		for _, scope := range rs.ScopeSpans {
			for _, span := range scope.Spans {
				if report.Spans++; report.Spans > maxOTelSpans {
					return nil, report, errOTel
				}
				events, unsupported, ok := mapSpan(span, resource)
				report.UnsupportedAttribute += unsupported
				if !ok {
					report.UnsupportedSpans++
					continue
				}
				report.MappedSpans++
				all = append(all, events...)
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		switch {
		case a.at != b.at:
			return a.at < b.at
		case a.phase != b.phase:
			return a.phase < b.phase
		case a.span != b.span:
			return a.span < b.span
		default:
			return a.env.ClientEventID < b.env.ClientEventID
		}
	})
	next := map[string]int64{}
	out := make([]Envelope, 0, len(all))
	for _, p := range all {
		seq := next[p.run]
		next[p.run]++
		p.env.Sequence = &seq
		out = append(out, p.env)
	}
	return out, report, nil
}

type attrSet map[string]otlpValue

func attrIndex(attrs []otlpAttr) attrSet {
	out := attrSet{}
	for _, a := range attrs {
		if _, dup := out[a.Key]; !dup {
			out[a.Key] = a.Value
		}
	}
	return out
}

func (s attrSet) str(key string) string {
	if v, ok := s[key]; ok && v.StringValue != nil {
		return *v.StringValue
	}
	return ""
}

func (s attrSet) integer(key string) *int64 {
	v, ok := s[key]
	if !ok || len(v.IntValue) == 0 {
		return nil
	}
	n, err := strconv.ParseInt(strings.Trim(string(v.IntValue), `"`), 10, 64)
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

func (s attrSet) strings(key string) []string {
	v, ok := s[key]
	if !ok {
		return nil
	}
	if v.StringValue != nil {
		return []string{*v.StringValue}
	}
	var out []string
	if v.ArrayValue != nil {
		for _, item := range v.ArrayValue.Values {
			if item.StringValue != nil {
				out = append(out, *item.StringValue)
			}
		}
	}
	return out
}

func (s attrSet) flag(key string) bool {
	v, ok := s[key]
	return ok && v.BoolValue != nil && *v.BoolValue
}

var consumed = map[string]bool{
	attrOperation: true, attrToolName: true, attrConv: true, attrRunID: true, attrTaskKind: true,
	attrToolConfig: true, attrActiveRev: true, attrURIs: true, attrReleaseSHA: true, attrUsed: true,
	attrOutcome: true, attrCheckRef: true, attrCheckResult: true, "gen_ai.agent.version": true,
	"gen_ai.request.model": true, "gen_ai.response.model": true, "gen_ai.usage.input_tokens": true,
	"gen_ai.usage.output_tokens": true, "error.type": true,
}

func nanoTime(raw json.RawMessage) (int64, bool) {
	n, err := strconv.ParseInt(strings.Trim(string(raw), `"`), 10, 64)
	return n, err == nil && n > 0
}

func stamp(nanos int64) string { return time.Unix(0, nanos).UTC().Format(time.RFC3339Nano) }

func statusOutcome(code json.RawMessage) Outcome {
	switch strings.Trim(string(code), `"`) {
	case "1", "STATUS_CODE_OK":
		return OutcomeSuccess
	case "2", "STATUS_CODE_ERROR":
		return OutcomeFailure
	default:
		return OutcomeUnknown
	}
}

// mapSpan returns the events for one span, the count of attributes it could
// not map, and whether the span was supported.
func mapSpan(span otlpSpan, resource attrSet) ([]pending, int, bool) {
	attrs := attrIndex(span.Attributes)
	unsupported := 0
	for key := range attrs {
		if !consumed[key] {
			unsupported++
		}
	}
	start, okStart := nanoTime(span.Start)
	end, okEnd := nanoTime(span.End)
	if !okStart || !traceIDPattern.MatchString(span.TraceID) || !spanIDPattern.MatchString(span.SpanID) {
		return nil, unsupported, false
	}
	if !okEnd || end < start {
		end = start
	}
	run := firstNonEmpty(attrs.str(attrRunID), resource.str(attrRunID), attrs.str(attrConv), span.TraceID)
	outcome := statusOutcome(span.Status.Code)
	if o := Outcome(attrs.str(attrOutcome)); o.Valid() {
		outcome = o
	}
	base := Envelope{RunID: run, TraceID: span.TraceID, SpanID: span.SpanID, TaskKind: attrs.str(attrTaskKind)}
	if span.ParentSpanID != "" {
		base.ParentSpanID = span.ParentSpanID
	}
	one := int64(SchemaVersion)
	id := func(phase string) string { return fmt.Sprintf("otel-%s-%s-%s", span.TraceID[:12], span.SpanID, phase) }
	errorCode := attrs.str("error.type")
	if errorCode != "" && !errorCodeFormat.MatchString(errorCode) {
		errorCode = ""
		unsupported++
	}
	switch attrs.str(attrOperation) {
	case "invoke_agent":
		started := base
		started.SchemaVersion, started.EventType, started.ClientEventID = &one, TypeRunStarted, id("started")
		started.OccurredAt = stamp(start)
		started.Attributes = &Attributes{
			AgentVersion:      firstNonEmpty(attrs.str("gen_ai.agent.version"), resource.str("service.version")),
			Model:             firstNonEmpty(attrs.str("gen_ai.request.model"), attrs.str("gen_ai.response.model")),
			ToolConfigVersion: attrs.str(attrToolConfig), ActiveRevision: attrs.str(attrActiveRev),
		}
		done := base
		done.SchemaVersion, done.EventType, done.ClientEventID = &one, TypeRunCompleted, id("completed")
		done.OccurredAt, done.Outcome, done.ErrorCode = stamp(end), outcome, errorCode
		done.InputTokens, done.OutputTokens = attrs.integer("gen_ai.usage.input_tokens"), attrs.integer("gen_ai.usage.output_tokens")
		if ref, result := attrs.str(attrCheckRef), Outcome(attrs.str(attrCheckResult)); ref != "" && result.Valid() {
			done.Attributes = &Attributes{CheckRef: ref, CheckOutcome: result}
		}
		return []pending{{start, 0, span.SpanID, run, started}, {end, 2, span.SpanID, run, done}}, unsupported, true
	case "execute_tool":
		ev := base
		ev.SchemaVersion, ev.EventType, ev.ClientEventID = &one, TypeToolCompleted, id("tool")
		ev.OccurredAt, ev.ToolName, ev.Outcome, ev.ErrorCode = stamp(end), attrs.str(attrToolName), outcome, errorCode
		ms := (end - start) / int64(time.Millisecond)
		ev.DurationMS = &ms
		return []pending{{end, 1, span.SpanID, run, ev}}, unsupported, ev.ToolName != ""
	case "retrieval":
		ev := base
		ev.SchemaVersion, ev.EventType, ev.ClientEventID = &one, TypeKnowledgeRetrieved, id("retrieved")
		if attrs.flag(attrUsed) {
			ev.EventType, ev.ClientEventID = TypeKnowledgeUsed, id("used")
		}
		ev.OccurredAt = stamp(end)
		sha := firstNonEmpty(attrs.str(attrReleaseSHA), Unknown)
		for _, uri := range attrs.strings(attrURIs) {
			ev.KnowledgeRefs = append(ev.KnowledgeRefs, KnowledgeRef{URI: uri, ReleaseSHA: sha})
		}
		return []pending{{end, 1, span.SpanID, run, ev}}, unsupported, len(ev.KnowledgeRefs) > 0
	default:
		return nil, unsupported, false
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// FromTranscript adapts the legacy trace document (internal/traces). It copies
// no turn text. Only the turn count is kept, and no completion is invented:
// the run stays in progress until a completion event is reported.
func FromTranscript(runID string, doc traces.Transcript, at time.Time) []Envelope {
	one, zero, turns := int64(SchemaVersion), int64(0), int64(len(doc.Turns))
	sum := sha256.Sum256([]byte(runID))
	return []Envelope{{
		SchemaVersion: &one, ClientEventID: "trace-" + hex.EncodeToString(sum[:16]), RunID: runID, EventType: TypeRunStarted,
		OccurredAt: at.UTC().Format(time.RFC3339Nano), Sequence: &zero, Attributes: &Attributes{TurnCount: &turns},
	}}
}
