// Package learningtest holds deterministic experience fixtures for the
// learning detectors. It is used by tests only. A scenario describes runs in a
// compact form and expands into real, validated experience envelopes, so the
// pure detector tests and the PostgreSQL replay tests exercise the same input.
package learningtest

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/google/uuid"
)

//go:embed scenarios.json
var scenariosJSON []byte

// Run describes one agent run.
type Run struct {
	ID    string `json:"id"`
	Actor string `json:"actor"`
	Task  string `json:"task"`
	// Release is the active revision and the release of every cited ref.
	Release   string   `json:"release"`
	Retrieved []string `json:"retrieved"`
	Used      []string `json:"used"`
	// ToolErrors are error codes of failing tool calls, one event each.
	ToolErrors []string `json:"tool_errors"`
	// Retries repeats each tool failure this many extra times, with new event
	// IDs. They are retries inside one run, not independent runs.
	Retries int `json:"retries"`
	// Outcome is the run.completed outcome. Empty means no completion event.
	Outcome  string `json:"outcome"`
	RunError string `json:"run_error"`
	// Check is an independent task check result.
	Check string `json:"check"`
	// CheckRef overrides the independent check reference ("check-" + ID).
	CheckRef string `json:"check_ref"`
	// Steps are ordered tool calls of a procedure (KF-30). Each is one
	// tool.completed event.
	Steps          []Step `json:"steps"`
	Corrections    int    `json:"corrections"`
	CorrectionText string `json:"correction_text"`
	// OffsetMinutes places the run after the scenario base time.
	OffsetMinutes int `json:"offset_minutes"`
}

// Step is one tool call of a run. Span and Parent are short names that expand
// to span IDs, so a fixture can declare an explicit dependency.
type Step struct {
	Tool string `json:"tool"`
	// Outcome defaults to success.
	Outcome string `json:"outcome"`
	Error   string `json:"error"`
	Span    string `json:"span"`
	Parent  string `json:"parent"`
}

// SpanID expands a short fixture name to a valid 16-digit span ID.
func SpanID(name string) string {
	if name == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("span:" + name))
	return hex.EncodeToString(sum[:8])
}

// Want is one expected candidate. Entity and Release may be empty to match any.
type Want struct {
	Kind     string `json:"kind"`
	Reason   string `json:"reason"`
	Entity   string `json:"entity"`
	Release  string `json:"release"`
	Task     string `json:"task"`
	Status   string `json:"status"`
	Distinct int    `json:"distinct"`
	// Reasons that must be among the candidate's reason codes.
	Reasons []string `json:"reasons"`
}

// Scenario is a named set of runs and the candidates the detectors must find.
type Scenario struct {
	Name string `json:"name"`
	Note string `json:"note"`
	Runs []Run  `json:"runs"`
	// Want lists every expected candidate. Nothing else may exist.
	Want []Want `json:"want"`
	// Gaps is the number of gaps that must exist after dispatch.
	Gaps int `json:"gaps"`
}

// Scenarios returns the embedded deterministic fixtures in file order.
func Scenarios() []Scenario {
	var doc struct {
		Scenarios []Scenario `json:"scenarios"`
	}
	if err := json.Unmarshal(scenariosJSON, &doc); err != nil {
		panic(fmt.Sprintf("learningtest: scenarios.json: %v", err))
	}
	return doc.Scenarios
}

// Named returns one scenario.
func Named(name string) Scenario {
	for _, s := range Scenarios() {
		if s.Name == name {
			return s
		}
	}
	panic("learningtest: unknown scenario " + name)
}

// Base is the fixture time origin.
var Base = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// Revision is a commit-shaped release used by the fixtures.
const Revision = "3f2a9c1d5b7e4a60918c2d4e6f8a0b1c3d5e7f90"

func one(n int64) *int64 { return &n }

// Envelopes expands the run into native events. prefix keeps client event IDs
// unique across scenarios that share a database.
func (r Run) Envelopes(prefix string) []experience.Envelope {
	runID := prefix + r.ID
	at := Base.Add(time.Duration(r.OffsetMinutes) * time.Minute)
	seq := int64(0)
	next := func() (int64, string) {
		s := seq
		seq++
		return s, at.Add(time.Duration(s) * time.Second).Format(time.RFC3339Nano)
	}
	release := r.Release
	if release == "" {
		release = Revision
	}
	refs := func(uris []string) []experience.KnowledgeRef {
		out := make([]experience.KnowledgeRef, len(uris))
		for i, u := range uris {
			out[i] = experience.KnowledgeRef{URI: u, ReleaseSHA: release}
		}
		return out
	}
	var out []experience.Envelope
	add := func(kind experience.EventType, tag string, fill func(*experience.Envelope)) {
		s, when := next()
		env := experience.Envelope{
			SchemaVersion: one(1), ClientEventID: fmt.Sprintf("%s-%s-%d", runID, tag, s), RunID: runID,
			EventType: kind, OccurredAt: when, Sequence: one(s),
		}
		if fill != nil {
			fill(&env)
		}
		out = append(out, env)
	}
	add(experience.TypeRunStarted, "start", func(e *experience.Envelope) {
		e.TaskKind = r.Task
		e.Attributes = &experience.Attributes{AgentVersion: "fixture-1", ActiveRevision: release}
	})
	if len(r.Retrieved) > 0 {
		add(experience.TypeKnowledgeRetrieved, "retrieved", func(e *experience.Envelope) { e.KnowledgeRefs = refs(r.Retrieved) })
	}
	if len(r.Used) > 0 {
		add(experience.TypeKnowledgeUsed, "used", func(e *experience.Envelope) { e.KnowledgeRefs = refs(r.Used) })
	}
	for _, code := range r.ToolErrors {
		for n := 0; n <= r.Retries; n++ {
			add(experience.TypeToolCompleted, "tool", func(e *experience.Envelope) {
				e.ToolName, e.Outcome, e.ErrorCode = "search-knowledge", experience.OutcomeFailure, code
			})
		}
	}
	for _, st := range r.Steps {
		add(experience.TypeToolCompleted, "step", func(e *experience.Envelope) {
			e.ToolName, e.Outcome, e.ErrorCode = st.Tool, experience.OutcomeSuccess, st.Error
			if st.Outcome != "" {
				e.Outcome = experience.Outcome(st.Outcome)
			}
			e.SpanID, e.ParentSpanID = SpanID(st.Span), SpanID(st.Parent)
		})
	}
	for n := 0; n < r.Corrections; n++ {
		add(experience.TypeHumanCorrected, "corr", func(e *experience.Envelope) { e.CorrectionText = r.CorrectionText })
	}
	if r.Outcome != "" {
		add(experience.TypeRunCompleted, "done", func(e *experience.Envelope) {
			e.Outcome, e.ErrorCode = experience.Outcome(r.Outcome), r.RunError
			if r.Check != "" {
				ref := r.CheckRef
				if ref == "" {
					ref = "check-" + r.ID
				}
				e.Attributes = &experience.Attributes{CheckRef: ref, CheckOutcome: experience.Outcome(r.Check)}
			}
		})
	}
	return out
}

// Batches expands a scenario into native batch bodies of at most 100 events.
func (s Scenario) Batches(prefix string) [][]byte {
	var all []experience.Envelope
	for _, run := range s.Runs {
		all = append(all, run.Envelopes(prefix)...)
	}
	var out [][]byte
	for i := 0; i < len(all); i += 100 {
		end := min(i+100, len(all))
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": all[i:end]})
		if err != nil {
			panic(err)
		}
		out = append(out, raw)
	}
	return out
}

// Actors returns the distinct actors of the scenario, sorted.
func (s Scenario) Actors() []string {
	seen := map[string]struct{}{}
	for _, r := range s.Runs {
		seen[r.Actor] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// Stored expands one run into validated stored events and its reduced summary,
// without a database. Events are received one second after they occurred.
func (r Run) Stored(workspace, prefix string) (experience.Summary, []experience.StoredEvent) {
	lim := experience.DefaultLimits()
	lim.AllowCorrectionText = true
	var events []experience.StoredEvent
	now := Base.Add(48 * time.Hour)
	for _, env := range r.Envelopes(prefix) {
		raw, err := json.Marshal(env)
		if err != nil {
			panic(err)
		}
		dec, rej := experience.DecodeEvent(raw, now, lim)
		if rej != nil {
			panic(fmt.Sprintf("learningtest: run %s event %s rejected: %s", r.ID, env.ClientEventID, rej.Code))
		}
		events = append(events, experience.StoredEvent{
			Event: dec.Event, ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(workspace+env.ClientEventID)).String(),
			WorkspaceID: workspace, ActorID: r.Actor, ReceivedAt: dec.Event.OccurredAt.Add(time.Second),
			ExpiresAt: now.Add(720 * time.Hour), Source: experience.SourceNative, PayloadDigest: dec.Digest,
		})
	}
	return experience.Reduce(workspace, r.Actor, prefix+r.ID, events, now), events
}
