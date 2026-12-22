package gaps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrSecret means the report was rejected and only a redacted audit row was kept.
var ErrSecret = errors.New("gap report contained a secret and was rejected")

// ErrConflict means the state transition is not allowed.
var ErrConflict = errors.New("gap state transition is not allowed")

// ErrDailyLimit means the reporter filed too many new gaps in the last 24 hours.
var ErrDailyLimit = errors.New("daily limit of new gap reports reached")

// DefaultMaxNewPerDay is the per-reporter cap on new, non-duplicate gaps.
const DefaultMaxNewPerDay = 50

// Service is the durable gap store.
type Service struct {
	DB *postgres.DB
	// MaxNewPerDay caps the new gaps one reporter may file in 24 hours. Zero
	// means DefaultMaxNewPerDay.
	MaxNewPerDay int
}

// NewService returns the Postgres-backed gap store.
func NewService(db *postgres.DB) *Service {
	return &Service{DB: db}
}

// Event is one append-only transition.
type Event struct {
	From   string `json:"from_state"`
	To     string `json:"to_state"`
	Actor  string `json:"actor"`
	Reason string `json:"reason"`
}

// Report stores a gap. The same agent and client_event_id returns the original
// row. A different agent with the same failure signature is linked as a duplicate.
func (s *Service) Report(ctx context.Context, report domain.GapReport, agentID string) (domain.Gap, error) {
	return s.ReportAs(ctx, report, agentID, auth.Principal{WorkspaceID: report.WorkspaceID})
}

// ErrActorRequired means the credential has no stable actor ID and the caller
// is not a trusted channel with a fixed identity, so its gaps can be neither
// stored nor read under an identity of its own.
var ErrActorRequired = errors.New("a stable actor identity is required")

// AgentKey returns the agent_id under which a principal's gaps are stored and
// read: "actor:"+actor for a credential with a valid actor ID. fallback names
// a trusted channel that has no actor (the stdio process, a curator over HTTP).
// With an empty fallback a credential without an actor gets ErrActorRequired:
// two such credentials must never share one idempotency namespace, daily cap or
// set of readable gaps. Every write and read path derives the key here, so a
// gap is always readable by the caller that filed it.
func AgentKey(principal auth.Principal, fallback string) (string, error) {
	if domain.ValidActorID(principal.ActorID) {
		return "actor:" + principal.ActorID, nil
	}
	if fallback == "" {
		return "", ErrActorRequired
	}
	if strings.HasPrefix(fallback, "actor:") {
		return "", errors.New("invalid agent id")
	}
	return fallback, nil
}

// ReportAs uses a caller identity authenticated independently of the report.
// agentID is the fallback identity of AgentKey: a credential with an actor ID
// is always stored under that actor.
func (s *Service) ReportAs(ctx context.Context, report domain.GapReport, agentID string, principal auth.Principal) (domain.Gap, error) {
	if err := domain.ValidateReport(report); err != nil {
		return domain.Gap{}, err
	}
	if principal.WorkspaceID != report.WorkspaceID {
		return domain.Gap{}, traces.ErrNotFound
	}
	agentID, err := AgentKey(principal, agentID)
	if err != nil {
		return domain.Gap{}, err
	}
	if findings := scanReport(report); len(findings) > 0 {
		if err := s.auditRejection(ctx, report.WorkspaceID, agentID, findings); err != nil {
			return domain.Gap{}, err
		}
		return domain.Gap{}, ErrSecret
	}
	report, redacted := redactReport(report)
	return s.report(ctx, report, agentID, principal, "", redacted, false)
}

// ReportRecurrence is ReportAs for a gap that recurs after an earlier gap was
// verified. recurrenceOf is that earlier gap. It is linked, never reopened or
// reset: the earlier gap keeps its state and history. The link is ignored when
// the report is an idempotent replay. The agent ID is derived from the
// principal's actor ID.
func (s *Service) ReportRecurrence(ctx context.Context, report domain.GapReport, principal auth.Principal, recurrenceOf string) (domain.Gap, error) {
	if recurrenceOf != "" {
		if _, err := uuid.Parse(recurrenceOf); err != nil {
			return domain.Gap{}, errors.New("invalid recurrence gap id")
		}
	}
	if err := domain.ValidateReport(report); err != nil {
		return domain.Gap{}, err
	}
	if principal.WorkspaceID != report.WorkspaceID {
		return domain.Gap{}, traces.ErrNotFound
	}
	if !domain.ValidActorID(principal.ActorID) {
		return domain.Gap{}, errors.New("recurrence reports need an actor identity")
	}
	agentID := "actor:" + principal.ActorID
	if findings := scanReport(report); len(findings) > 0 {
		if err := s.auditRejection(ctx, report.WorkspaceID, agentID, findings); err != nil {
			return domain.Gap{}, err
		}
		return domain.Gap{}, ErrSecret
	}
	report, redacted := redactReport(report)
	return s.report(ctx, report, agentID, principal, recurrenceOf, redacted, false)
}

func (s *Service) report(ctx context.Context, report domain.GapReport, agentID string, principal auth.Principal, recurrenceOf string, redacted []policy.Finding, retried bool) (domain.Gap, error) {
	var gap domain.Gap
	err := s.DB.WithWorkspace(ctx, report.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		if report.TraceRef != nil {
			id := strings.TrimPrefix(*report.TraceRef, "trace:")
			if err := traces.AuthorizeLink(ctx, tx, principal, report.AgentRunID, id); err != nil {
				return err
			}
		}
		existing, err := findIdempotent(ctx, tx, report.WorkspaceID, agentID, report.ClientEventID)
		if err == nil {
			// An idempotency key never adds or substitutes a trace link.
			if report.TraceRef != nil && (existing.Report.TraceRef == nil ||
				*existing.Report.TraceRef != *report.TraceRef || existing.Report.AgentRunID != report.AgentRunID) {
				return traces.ErrNotFound
			}
			if report.TraceRef == nil {
				existing.Report.TraceRef = nil
			}
			gap = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		sig := signature(report)
		canonical, err := findOpen(ctx, tx, report.WorkspaceID, sig)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		gap = domain.Gap{
			ID:               uuid.NewString(),
			State:            domain.StateNew,
			DedupeSignature:  sig,
			ReportedSeverity: report.Severity,
			Report:           report,
		}
		reason := "accepted"
		if canonical.ID != "" {
			gap.State = domain.StateDuplicate
			gap.CanonicalID = canonical.ID
			reason = "linked to existing investigation " + canonical.ID
		} else {
			// A duplicate starts no curation. Only a new gap counts.
			limit := s.MaxNewPerDay
			if limit <= 0 {
				limit = DefaultMaxNewPerDay
			}
			var recent int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND agent_id=$2
                AND canonical_gap_id IS NULL AND created_at > now() - interval '24 hours'`, report.WorkspaceID, agentID).Scan(&recent); err != nil {
				return fmt.Errorf("count recent gaps: %w", err)
			}
			if recent >= limit {
				return ErrDailyLimit
			}
		}
		if err := insertGap(ctx, tx, &gap, agentID, principal, recurrenceOf); err != nil {
			return err
		}
		if len(redacted) > 0 {
			// The record names the fields and kinds that were redacted, never
			// the values.
			if _, err := audit.Append(ctx, tx, report.WorkspaceID, audit.Event{Actor: agentID, Action: "gap-pii-redacted", ObjectType: "gap_report",
				ObjectID: gap.ID, Details: map[string]any{"findings": redacted}}); err != nil {
				return err
			}
		}
		return insertEvent(ctx, tx, report.WorkspaceID, gap.ID, "", gap.State, agentID, reason)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && !retried {
			return s.report(ctx, report, agentID, principal, recurrenceOf, redacted, true)
		}
		return domain.Gap{}, fmt.Errorf("report gap: %w", err)
	}
	return gap, nil
}

// validGapID reports whether id is the canonical text of a UUID. Anything else
// cannot name a gap and is answered as not found, never sent to the database.
func validGapID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// Status returns one gap in the workspace with its status details.
func (s *Service) Status(ctx context.Context, workspaceID, id string) (domain.Gap, error) {
	if !validGapID(id) {
		return domain.Gap{}, ErrNotFound
	}
	var gap domain.Gap
	err := s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if gap, err = loadGap(ctx, tx, workspaceID, id); err != nil {
			return err
		}
		return addDetails(ctx, tx, workspaceID, &gap, true)
	})
	if err != nil {
		return domain.Gap{}, fmt.Errorf("gap status: %w", err)
	}
	return gap, nil
}

// Default and largest page of a gap list.
const (
	DefaultListPage = 50
	MaxListPage     = 200
)

// ownedBy limits a gap read to the gaps an agent filed and the canonical gap
// of a duplicate it filed. $1 is the workspace and $2 the agent ID.
const ownedBy = `(
		    agent_id = $2
		    OR id IN (
		        SELECT canonical_gap_id FROM gap_reports
		        WHERE workspace_id = $1 AND agent_id = $2 AND canonical_gap_id IS NOT NULL
		    )
		)`

// forAgent is the view of gap that the agent reader may see. A gap another
// agent filed (the canonical gap of a duplicate the reader filed) keeps its
// state and metadata only: its report text, run ID, idempotency key and
// suggested edit were written by someone else and are not returned.
func forAgent(gap domain.Gap, owner, reader string) domain.Gap {
	if owner == reader {
		return gap
	}
	gap.Report = domain.GapReport{
		WorkspaceID: gap.Report.WorkspaceID, Category: gap.Report.Category, Severity: gap.Report.Severity,
	}
	return gap
}

// ListForAgent returns a page of the gaps this agent filed and the canonical
// gap of a duplicate it filed, newest first, after the cursor. agentID is the
// value AgentKey derives.
func (s *Service) ListForAgent(ctx context.Context, workspaceID, agentID string, after experience.Cursor, limit int) ([]domain.Gap, error) {
	if agentID == "" {
		return nil, ErrActorRequired
	}
	return s.listGaps(ctx, workspaceID, ownedBy, agentID, after, limit)
}

// StatusForAgent returns one gap the agent may read, with its status details.
// Another agent's gap is indistinguishable from a missing gap.
func (s *Service) StatusForAgent(ctx context.Context, workspaceID, id, agentID string) (domain.Gap, error) {
	if !validGapID(id) || agentID == "" {
		return domain.Gap{}, ErrNotFound
	}
	var gap domain.Gap
	err := s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		row, owner, err := scanGapOwner(tx.QueryRow(ctx, selectGap+` FROM gap_reports
			WHERE workspace_id = $1 AND id = $3::uuid AND `+ownedBy, workspaceID, agentID, id))
		if err != nil {
			return err
		}
		gap = forAgent(row, owner, agentID)
		// An agent gets the pull request number and state, not its URL: the
		// proposal is unapproved content behind a curator-only route.
		return addDetails(ctx, tx, workspaceID, &gap, false)
	})
	if err != nil {
		return domain.Gap{}, fmt.Errorf("gap status: %w", err)
	}
	return gap, nil
}

// List returns every gap in the workspace, newest first. It is the operator
// CLI's read. The HTTP API pages with ListPage.
func (s *Service) List(ctx context.Context, workspaceID string) ([]domain.Gap, error) {
	return s.listGaps(ctx, workspaceID, "$2::text = ''", "", experience.Cursor{}, unbounded)
}

// ListPage returns a page of the gaps in the workspace, newest first, after
// the cursor.
func (s *Service) ListPage(ctx context.Context, workspaceID string, after experience.Cursor, limit int) ([]domain.Gap, error) {
	return s.listGaps(ctx, workspaceID, "$2::text = ''", "", after, limit)
}

// unbounded is the limit of a list with no page bound.
const unbounded = -1

// GapCursor is the position of gap in a list.
func GapCursor(gap domain.Gap) experience.Cursor {
	return experience.Cursor{At: gap.CreatedAt, ID: gap.ID}
}

// listGaps pages gaps newest first on (created_at, id). where may use $1 (the
// workspace) and $2 (the agent ID).
func (s *Service) listGaps(ctx context.Context, workspaceID, where, agentID string, after experience.Cursor, limit int) ([]domain.Gap, error) {
	var bound *int
	switch {
	case limit == unbounded:
	case limit <= 0 || limit > MaxListPage:
		bound = new(DefaultListPage)
	default:
		bound = &limit
	}
	var at *time.Time
	afterID := uuid.Nil.String()
	if !after.IsZero() {
		if !validGapID(after.ID) {
			return nil, ErrInvalidCursor
		}
		t := after.At
		at, afterID = &t, after.ID
	}
	var out []domain.Gap
	err := s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, selectGap+`
			FROM gap_reports
			WHERE workspace_id = $1 AND `+where+`
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3::timestamptz, $4::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $5
		`, workspaceID, agentID, at, afterID, bound)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			gap, owner, err := scanGapOwner(rows)
			if err != nil {
				return err
			}
			if agentID != "" {
				gap = forAgent(gap, owner, agentID)
			}
			out = append(out, gap)
		}
		return rows.Err()
	})
	if err != nil {
		return []domain.Gap{}, fmt.Errorf("list gaps: %w", err)
	}
	if out == nil {
		out = []domain.Gap{}
	}
	return out, nil
}

// Transition moves a gap and appends an event.
func (s *Service) Transition(ctx context.Context, workspaceID, id, to, actor, reason string) (domain.Gap, error) {
	if actor == "" || reason == "" {
		return domain.Gap{}, errors.New("actor and reason are required")
	}
	if !validGapID(id) {
		return domain.Gap{}, ErrNotFound
	}
	var gap domain.Gap
	err := s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		// Lock the row so two concurrent transitions are serialised and the
		// second validates against the state the first left.
		var locked string
		if err := tx.QueryRow(ctx, `SELECT state FROM gap_reports WHERE workspace_id = $2 AND id = $1 FOR UPDATE`, id, workspaceID).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		current, err := loadGap(ctx, tx, workspaceID, id)
		if err != nil {
			return err
		}
		if !domain.CanTransition(current.State, to) {
			return ErrConflict
		}
		tag, err := tx.Exec(ctx, `
			UPDATE gap_reports SET state = $2, updated_at = now() WHERE workspace_id = $4 AND id = $1 AND state = $3
		`, id, to, locked, workspaceID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		if err := insertEvent(ctx, tx, workspaceID, id, current.State, to, actor, reason); err != nil {
			return err
		}
		gap, err = loadGap(ctx, tx, workspaceID, id)
		return err
	})
	if err != nil {
		return domain.Gap{}, fmt.Errorf("transition gap: %w", err)
	}
	return gap, nil
}

// FeedbackAs stores an observation for the authenticated principal and
// classifies it. The workspace, the actor and the role come from the principal.
// A forged field cannot change them. See package feedback for the contract.
func (s *Service) FeedbackAs(ctx context.Context, fb domain.Feedback, principal auth.Principal) (feedback.Ack, error) {
	ack, err := feedback.Store{DB: s.DB}.Submit(ctx, feedback.Submission{
		WorkspaceID: fb.WorkspaceID, Principal: principal, Channel: feedback.ChannelMCP, KnowledgeURI: fb.KnowledgeURI,
		Revision: fb.Revision, Observation: fb.Observation, RunID: fb.AgentRunID, SourceEventID: fb.SourceEventID,
		Hints: feedback.Hints{Kind: fb.Kind, Scope: fb.Scope, ScopeID: fb.ScopeID, ValidUntil: fb.ValidUntil},
	})
	if errors.Is(err, feedback.ErrSecret) {
		// Existing callers test for gaps.ErrSecret.
		return ack, fmt.Errorf("%w: %w", ErrSecret, feedback.ErrSecret)
	}
	return ack, err
}

// Events returns the append-only history of a gap.
func (s *Service) Events(ctx context.Context, workspaceID, id string) ([]Event, error) {
	if !validGapID(id) {
		return nil, ErrNotFound
	}
	var out []Event
	err := s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT coalesce(from_state, ''), to_state, actor, reason
			FROM gap_events WHERE workspace_id = $2 AND gap_id = $1 ORDER BY created_at, id
		`, id, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event Event
			if err := rows.Scan(&event.From, &event.To, &event.Actor, &event.Reason); err != nil {
				return err
			}
			out = append(out, event)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("gap events: %w", err)
	}
	return out, nil
}

func (s *Service) auditRejection(ctx context.Context, workspaceID, actor string, findings []policy.Finding) error {
	payload := map[string]any{
		"redacted": true,
		"findings": findings,
	}
	details, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal secret rejection: %w", err)
	}
	// The payload holds only rule and field names. Scan it once more with every
	// secret rule as the last guard before it reaches the audit log; the AKIA
	// check keeps the earlier, narrower guard.
	if raw := string(details); len(policy.ScanSecrets("audit", raw)) > 0 || strings.Contains(raw, "AKIA") {
		return errors.New("refusing to write an audit record that still contains a secret")
	}
	err = s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, workspaceID, audit.Event{
			Actor: actor, Action: "reject-secret", ObjectType: "gap_report", Details: payload,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("audit secret rejection: %w", err)
	}
	return nil
}

func scanReport(report domain.GapReport) []policy.Finding {
	fields := []struct{ name, value string }{
		{"summary", report.Summary},
		{"observed", report.Observed},
		{"expected", report.Expected},
		{"task_kind", report.TaskKind},
		{"agent_run_id", report.AgentRunID},
		{"client_event_id", report.ClientEventID},
	}
	var out []policy.Finding
	for _, field := range fields {
		out = append(out, policy.ScanSecrets(field.name, field.value)...)
	}
	if edit := report.Suggested; edit != nil {
		out = append(out, policy.ScanSecrets("suggested_path", edit.Path)...)
		out = append(out, policy.ScanSecrets("suggested_old", edit.Old)...)
		out = append(out, policy.ScanSecrets("suggested_new", edit.New)...)
	}
	for _, ref := range append(append([]string{}, report.KnowledgeRefs...), report.EvidenceRefs...) {
		out = append(out, policy.ScanSecrets("ref", ref)...)
	}
	return out
}

// redactReport replaces personal data in the stored free-text fields with
// fixed markers (policy.RedactPII) and returns which kinds were found where.
// A report is redacted rather than rejected: the gap is still a useful signal
// once the value is gone, and a detector false positive costs a few
// characters instead of the whole report. Secrets are still rejected. The
// signature is computed from the redacted text, so duplicates still link.
func redactReport(report domain.GapReport) (domain.GapReport, []policy.Finding) {
	var findings []policy.Finding
	for _, field := range []struct {
		name  string
		value *string
	}{{"summary", &report.Summary}, {"observed", &report.Observed}, {"expected", &report.Expected}} {
		if found := policy.ScanPII(field.name, *field.value); len(found) > 0 {
			findings = append(findings, found...)
			*field.value = policy.RedactPII(*field.value)
		}
	}
	if report.Suggested != nil {
		edit := *report.Suggested
		for _, field := range []struct {
			name  string
			value *string
		}{{"suggested_old", &edit.Old}, {"suggested_new", &edit.New}} {
			if found := policy.ScanPII(field.name, *field.value); len(found) > 0 {
				findings = append(findings, found...)
				*field.value = policy.RedactPII(*field.value)
			}
		}
		report.Suggested = &edit
	}
	return report, findings
}

func signature(report domain.GapReport) string {
	refs := slices.Clone(report.KnowledgeRefs)
	slices.Sort(refs)
	payload := strings.Join([]string{
		report.WorkspaceID,
		report.Category,
		normalize(report.Observed),
		normalize(report.Expected),
		strings.Join(refs, ","),
	}, "\n")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func normalize(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func findIdempotent(ctx context.Context, tx pgx.Tx, workspaceID, agentID, clientEventID string) (domain.Gap, error) {
	row := tx.QueryRow(ctx, `
		SELECT id FROM gap_reports
		WHERE agent_id = $1 AND client_event_id = $2 AND workspace_id = $3
	`, agentID, clientEventID, workspaceID)
	var id string
	if err := row.Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Gap{}, ErrNotFound
		}
		return domain.Gap{}, err
	}
	return loadGap(ctx, tx, workspaceID, id)
}

func findOpen(ctx context.Context, tx pgx.Tx, workspaceID, sig string) (domain.Gap, error) {
	row := tx.QueryRow(ctx, `
		SELECT id FROM gap_reports
		WHERE workspace_id = $2 AND dedupe_signature = $1
		  AND canonical_gap_id IS NULL
		  AND state IN ('new','triaged','investigating','proposal-ready','awaiting-review','accepted','published')
		FOR UPDATE
	`, sig, workspaceID)
	var id string
	if err := row.Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Gap{}, ErrNotFound
		}
		return domain.Gap{}, err
	}
	return loadGap(ctx, tx, workspaceID, id)
}

// insertGap stores the gap and sets the times the database gave it.
func insertGap(ctx context.Context, tx pgx.Tx, gap *domain.Gap, agentID string, principal auth.Principal, recurrenceOf string) error {
	report := gap.Report
	if report.KnowledgeRefs == nil {
		report.KnowledgeRefs = []string{}
	}
	if report.EvidenceRefs == nil {
		report.EvidenceRefs = []string{}
	}
	// A suggested edit is stored as JSON, or NULL when there is none.
	var suggested []byte
	if report.Suggested != nil {
		var err error
		if suggested, err = json.Marshal(report.Suggested); err != nil {
			return fmt.Errorf("encode suggested edit: %w", err)
		}
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO gap_reports (
			id, workspace_id, agent_id, agent_run_id, task_kind, category, summary, observed, expected,
			knowledge_refs, evidence_refs, trace_ref, client_event_id, reported_severity, state,
			dedupe_signature, failure_signature, canonical_gap_id, source_revision, trace_actor, trace_curator, recurrence_of,
			suggested_edit
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9,
			$10, $11, $12, $13, $14, $15,
			$16, $16, NULLIF($17, '')::uuid, '', CASE WHEN $12::text IS NOT NULL THEN $18::text END, $12 IS NOT NULL AND $19, NULLIF($20, '')::uuid,
			$21::jsonb
		)
		RETURNING created_at, updated_at
	`, gap.ID, report.WorkspaceID, agentID, report.AgentRunID, report.TaskKind, report.Category, report.Summary, report.Observed, report.Expected,
		report.KnowledgeRefs, report.EvidenceRefs, report.TraceRef, report.ClientEventID, report.Severity, gap.State,
		gap.DedupeSignature, gap.CanonicalID, principal.ActorID, principal.Role == auth.RoleCurator, recurrenceOf, suggested).Scan(&gap.CreatedAt, &gap.UpdatedAt)
	if err != nil {
		return fmt.Errorf("insert gap: %w", err)
	}
	gap.CreatedAt, gap.UpdatedAt = gap.CreatedAt.UTC(), gap.UpdatedAt.UTC()
	return nil
}

func insertEvent(ctx context.Context, tx pgx.Tx, workspaceID, gapID, from, to, actor, reason string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO gap_events (id, workspace_id, gap_id, from_state, to_state, actor, reason)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7)
	`, uuid.NewString(), workspaceID, gapID, from, to, actor, reason)
	if err != nil {
		return fmt.Errorf("insert gap event: %w", err)
	}
	return nil
}

// selectGap is the column list scanGap reads.
const selectGap = `
		SELECT id, state, coalesce(canonical_gap_id::text, ''), dedupe_signature, reported_severity,
		       agent_run_id, task_kind, category, summary, observed, expected,
		       knowledge_refs, evidence_refs, trace_ref, client_event_id, created_at, updated_at,
		       suggested_edit, agent_id, workspace_id`

func loadGap(ctx context.Context, tx pgx.Tx, workspaceID, id string) (domain.Gap, error) {
	return scanGap(tx.QueryRow(ctx, selectGap+` FROM gap_reports WHERE workspace_id = $1 AND id = $2`, workspaceID, id))
}

// ErrInvalidCursor means a list cursor does not name a position.
var ErrInvalidCursor = errors.New("invalid gap list cursor")

// reasonCodePattern accepts a recorded transition reason that is a stable
// code. Free-text reasons (which can quote curator output) are never returned.
var reasonCodePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,63}$`)

// reasonStates are the states whose recorded reason a status read returns.
var reasonStates = map[string]bool{
	domain.StateInsufficientEvidence: true, domain.StateRejected: true, domain.StateCancelled: true,
	domain.StateFailed: true, domain.StateDuplicate: true, domain.StateVerified: true,
}

// addDetails adds what existing rows already record about a gap's progress:
// the reason code of its latest terminal or insufficient-evidence transition,
// the pull request of its latest proposal, and the release that verified it.
// Each is a read of rows other paths write. Nothing here creates state.
func addDetails(ctx context.Context, tx pgx.Tx, workspaceID string, gap *domain.Gap, withURL bool) error {
	if reasonStates[gap.State] {
		var reason string
		err := tx.QueryRow(ctx, `SELECT reason FROM gap_events WHERE workspace_id = $3 AND gap_id = $1 AND to_state = $2
			ORDER BY created_at DESC, id DESC LIMIT 1`, gap.ID, gap.State, workspaceID).Scan(&reason)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// A reason such as "invalid-procedure-skill: <detail>" keeps only its
		// leading code. A reason that is prose is not returned at all.
		code, _, _ := strings.Cut(reason, ":")
		code, _, _ = strings.Cut(code, ";")
		if code = strings.TrimSpace(code); reasonCodePattern.MatchString(code) {
			gap.ReasonCode = code
		}
	}
	// The pull request is the one of the proposal of the gap's latest
	// investigation attempt that has one; failing that, of the latest proposal
	// that lists the gap. An open pull request is not published knowledge.
	var number int
	var url, approval string
	err := tx.QueryRow(ctx, `SELECT p.git_pr_number, p.git_pr_url, p.approval_status FROM proposals p
		LEFT JOIN investigation_attempts a ON (a.workspace_id, a.proposal_id) = (p.workspace_id, p.id) AND a.gap_id = $1::uuid
		WHERE p.workspace_id = $2 AND $1::uuid = ANY(p.gap_ids) AND p.git_pr_number > 0
		ORDER BY a.created_at DESC NULLS LAST, p.created_at DESC, p.id DESC LIMIT 1`, gap.ID, workspaceID).Scan(&number, &url, &approval)
	switch {
	case err == nil:
		gap.PullRequest = &domain.GapPullRequest{Number: number, State: pullRequestState(approval)}
		if withURL {
			gap.PullRequest.URL = url
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	if gap.State == domain.StateVerified {
		var release domain.GapRelease
		err := tx.QueryRow(ctx, `SELECT e.release_id::text, r.git_sha FROM gap_release_effects e
			JOIN knowledge_releases r ON (r.workspace_id, r.id) = (e.workspace_id, e.release_id)
			WHERE e.workspace_id = $2 AND e.gap_id = $1 AND e.effect = 'effective'
			ORDER BY e.recorded_at DESC, e.release_id DESC LIMIT 1`, gap.ID, workspaceID).Scan(&release.ID, &release.SHA)
		switch {
		case err == nil:
			gap.Release = &release
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanGap(row scanner) (domain.Gap, error) {
	gap, _, err := scanGapOwner(row)
	return gap, err
}

// scanGapOwner is scanGap that also returns the agent ID that filed the gap.
func scanGapOwner(row scanner) (domain.Gap, string, error) {
	var gap domain.Gap
	var trace *string
	var suggested []byte
	var agentID string
	err := row.Scan(&gap.ID, &gap.State, &gap.CanonicalID, &gap.DedupeSignature, &gap.ReportedSeverity,
		&gap.Report.AgentRunID, &gap.Report.TaskKind, &gap.Report.Category, &gap.Report.Summary, &gap.Report.Observed, &gap.Report.Expected,
		&gap.Report.KnowledgeRefs, &gap.Report.EvidenceRefs, &trace, &gap.Report.ClientEventID, &gap.CreatedAt, &gap.UpdatedAt,
		&suggested, &agentID, &gap.Report.WorkspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Gap{}, "", ErrNotFound
	}
	if err != nil {
		return domain.Gap{}, "", err
	}
	gap.Report.TraceRef = trace
	gap.Report.Severity = gap.ReportedSeverity
	if len(suggested) > 0 {
		var edit domain.SuggestedEdit
		if err := json.Unmarshal(suggested, &edit); err != nil {
			return domain.Gap{}, "", fmt.Errorf("decode suggested edit: %w", err)
		}
		gap.Report.Suggested = &edit
	}
	gap.CreatedAt, gap.UpdatedAt = gap.CreatedAt.UTC(), gap.UpdatedAt.UTC()
	return gap, agentID, nil
}

// Linked returns the canonical gap and every submission that points at it.
func (s *Service) Linked(ctx context.Context, workspaceID, id string) (domain.Gap, []domain.Gap, error) {
	if !validGapID(id) {
		return domain.Gap{}, nil, ErrNotFound
	}
	var canonical domain.Gap
	var related []domain.Gap
	err := s.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		gap, err := loadGap(ctx, tx, workspaceID, id)
		if err != nil {
			return err
		}
		canonicalID := gap.ID
		if gap.CanonicalID != "" {
			canonicalID = gap.CanonicalID
		}
		canonical, err = loadGap(ctx, tx, workspaceID, canonicalID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, selectGap+`
			FROM gap_reports WHERE workspace_id = $2 AND canonical_gap_id = $1 ORDER BY created_at, id
		`, canonicalID, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanGap(rows)
			if err != nil {
				return err
			}
			related = append(related, item)
		}
		return rows.Err()
	})
	if err != nil {
		return domain.Gap{}, nil, fmt.Errorf("linked gaps: %w", err)
	}
	return canonical, related, nil
}

// ErrUnknownGap means the gap id does not name a gap of this workspace. It is
// the same error as ErrNotFound, so either name matches with errors.Is.
var ErrUnknownGap = ErrNotFound

// LinkRetrievalCase records the explicit operator link that lets a retrieval
// benchmark case prove a gap. The caller has checked the case against the
// benchmark. A link is never changed or removed. It reports whether the link
// was new.
func (s *Service) LinkRetrievalCase(ctx context.Context, workspace, gapID, caseID, actor string) (bool, error) {
	if parsed, err := uuid.Parse(gapID); err != nil || parsed.String() != gapID || caseID == "" || actor == "" {
		return false, ErrUnknownGap
	}
	var created bool
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id) VALUES ($1,$2,$3)
            ON CONFLICT DO NOTHING`, workspace, gapID, caseID)
		if err != nil {
			return err
		}
		if created = tag.RowsAffected() == 1; !created {
			return nil
		}
		_, err = audit.Append(ctx, tx, workspace, audit.Event{Actor: actor, Action: "gap-retrieval-case-linked", ObjectType: "gap", ObjectID: gapID,
			Details: map[string]any{"case_id": caseID}})
		return err
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23503" {
		return false, ErrUnknownGap
	}
	if err != nil {
		return false, fmt.Errorf("link retrieval case: %w", err)
	}
	return created, nil
}

// pullRequestState maps a proposal's approval status to the state of its pull
// request: merged, closed (rejected) or open.
func pullRequestState(approval string) string {
	switch approval {
	case "merged":
		return "merged"
	case "rejected":
		return "closed"
	}
	return "open"
}
