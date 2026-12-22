package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Store persists feedback under workspace row-level security. Every method is
// scoped to the workspace named in its arguments, and every query carries the
// workspace so a UUID alone never selects a row.
type Store struct {
	DB *postgres.DB
	// Clock supplies the time. Nil means time.Now. Tests inject a fixed clock.
	Clock func() time.Time
}

func (s Store) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC().Truncate(time.Microsecond)
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (s Store) ready() error {
	if s.DB == nil {
		return ErrNotConfigured
	}
	return nil
}

// Submission is one observation from an authenticated caller. The actor and
// the role come from Principal. Nothing in the request body can set them.
type Submission struct {
	WorkspaceID  string
	Principal    auth.Principal
	Channel      Channel
	KnowledgeURI string
	Revision     string
	Observation  string
	RunID        string
	// SourceEventID is the client idempotency key. Without one the server
	// assigns an ID and a replay is a new observation.
	SourceEventID string
	Hints         Hints
}

func digestOf(parts ...string) string {
	sum := sha256.Sum256([]byte("akf-feedback/v1\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// Submit validates, sanitises, stores and classifies one observation. A
// replay with the same key and content returns the first acknowledgement. The
// same key with different content is ErrConflict. A credential in the text is
// rejected and only rule names are audited.
func (s Store) Submit(ctx context.Context, sub Submission) (Ack, error) {
	if err := s.ready(); err != nil {
		return Ack{}, err
	}
	if err := domain.ValidateWorkspaceID(sub.WorkspaceID); err != nil {
		return Ack{}, err
	}
	p := sub.Principal
	if p.WorkspaceID != sub.WorkspaceID {
		return Ack{}, ErrNotFound
	}
	switch p.Role {
	case auth.RoleAgent, auth.RoleCurator, auth.RoleReviewer:
	default:
		return Ack{}, ErrForbidden
	}
	// An observation is owned by who made it: an agent reads back only its own,
	// and one without an owner could never be followed up.
	actor := p.ActorID
	if !domain.ValidActorID(actor) {
		return Ack{}, ErrActorRequired
	}
	if sub.Channel != ChannelMCP && sub.Channel != ChannelHTTP {
		return Ack{}, ErrForbidden
	}
	if !uriPattern.MatchString(sub.KnowledgeURI) {
		return Ack{}, invalid(CodeInvalidURI)
	}
	if sub.Revision == "" || len(sub.Revision) > 64 {
		return Ack{}, invalid(CodeInvalidRelease)
	}
	if sub.RunID != "" && !runPattern.MatchString(sub.RunID) {
		return Ack{}, invalid(CodeInvalidRun)
	}
	if sub.SourceEventID != "" && !eventPattern.MatchString(sub.SourceEventID) {
		return Ack{}, invalid(CodeInvalidEventID)
	}
	text, screen, rules, err := sanitise(sub.Observation)
	if errors.Is(err, ErrSecret) {
		if aerr := s.auditSecret(ctx, sub.WorkspaceID, actor, rules); aerr != nil {
			return Ack{}, aerr
		}
		return Ack{}, ErrSecret
	}
	if err != nil {
		return Ack{}, err
	}
	hints, err := cleanHints(sub.Hints)
	if err != nil {
		return Ack{}, err
	}
	row := newRow{
		ws: sub.WorkspaceID, uri: sub.KnowledgeURI, revision: sub.Revision, run: sub.RunID, actor: actor, role: p.Role,
		channel: sub.Channel, event: sub.SourceEventID, text: text, screen: screen, hints: hints,
	}
	var ack Ack
	err = s.DB.WithWorkspace(ctx, sub.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.checkRelease(ctx, tx, row); err != nil {
			return err
		}
		if err := s.checkRunOwner(ctx, tx, row); err != nil {
			return err
		}
		var err error
		ack, err = s.insert(ctx, tx, row)
		return err
	})
	if err != nil {
		return ack, fmt.Errorf("submit feedback: %w", err)
	}
	return ack, nil
}

func cleanHints(h Hints) (Hints, error) {
	if len(h.Kind) > 40 || len(h.Scope) > 40 || len(h.ScopeID) > 128 || len(h.ValidUntil) > 40 {
		return Hints{}, invalid(CodeInvalidHint)
	}
	if h.ScopeID != "" && !teamPattern.MatchString(h.ScopeID) {
		return Hints{}, invalid(CodeInvalidHint)
	}
	return h, nil
}

type newRow struct {
	ws, uri, revision, run, actor, role string
	channel                             Channel
	event, text, screen                 string
	hints                               Hints
	subject                             string
	createdAt                           time.Time
	expiresAt                           *time.Time
	// trusted marks a row built by the server from its own records. It skips
	// the client checks on release and run ownership.
	trusted bool
}

func (s Store) auditSecret(ctx context.Context, ws, actor string, rules []string) error {
	return s.DB.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, ws, audit.Event{Actor: actor, Action: "reject-secret", ObjectType: "feedback",
			Details: map[string]any{"redacted": true, "rules": rules}})
		return err
	})
}

// checkRelease accepts a release the workspace published, or a revision a run
// the caller owns recorded seeing. A staged candidate is never either.
func (s Store) checkRelease(ctx context.Context, tx pgx.Tx, r newRow) error {
	if r.trusted {
		return nil
	}
	var known bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM knowledge_releases WHERE workspace_id=$1 AND git_sha=$2)
		OR EXISTS(SELECT 1 FROM workspaces WHERE id=$1 AND published_sha=$2 AND $2 <> '')`, r.ws, r.revision).Scan(&known); err != nil {
		return fmt.Errorf("check feedback release: %w", err)
	}
	if known {
		return nil
	}
	if !releasePattern.MatchString(r.revision) || r.run == "" {
		return invalid(CodeUnknownRelease)
	}
	known, err := experience.RunCitesRevision(ctx, tx, r.ws, r.run, r.actor, r.revision)
	if err != nil {
		return err
	}
	if !known {
		return invalid(CodeUnknownRelease)
	}
	return nil
}

// checkRunOwner refuses an observation attached to a run another actor owns.
// An unrecorded run is accepted and simply never counts as the caller's.
func (s Store) checkRunOwner(ctx context.Context, tx pgx.Tx, r newRow) error {
	if r.trusted || r.run == "" || r.role != auth.RoleAgent {
		return nil
	}
	other, err := experience.ForeignRun(ctx, tx, r.ws, r.run, r.actor)
	if err != nil {
		return err
	}
	if !other {
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM gap_reports WHERE workspace_id=$1 AND agent_run_id=$2 AND agent_id LIKE 'actor:%' AND agent_id<>'actor:'||$3)`,
			r.ws, r.run, r.actor).Scan(&other)
		if err != nil {
			return fmt.Errorf("check run owner: %w", err)
		}
	}
	if other {
		return invalid(CodeRunNotOwned)
	}
	return nil
}

func parseHintTime(h Hints) any {
	if h.ValidUntil == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, h.ValidUntil)
	if err != nil {
		return nil
	}
	return t.UTC()
}

// insert writes the observation and its first classification in one
// transaction, then audits it. It is idempotent on the source event ID.
func (s Store) insert(ctx context.Context, tx pgx.Tx, r newRow) (Ack, error) {
	now := r.createdAt
	if now.IsZero() {
		now = s.now()
	}
	id := uuid.NewString()
	event := r.event
	if event == "" {
		event = "server:" + id
	}
	digest := digestOf(r.uri, r.revision, r.run, r.text, r.hints.Kind, r.hints.Scope, r.hints.ScopeID, r.hints.ValidUntil)
	expires := r.expiresAt
	if expires == nil {
		var days int
		if err := tx.QueryRow(ctx, `SELECT retention_days FROM workspaces WHERE id=$1`, r.ws).Scan(&days); err != nil {
			return Ack{}, fmt.Errorf("read retention days: %w", err)
		}
		t := now.Add(time.Duration(days) * 24 * time.Hour)
		expires = &t
	}
	tag, err := tx.Exec(ctx, `INSERT INTO feedback(id,workspace_id,knowledge_uri,revision,observation,agent_run_id,created_at,actor_id,actor_role,channel,
		source_event_id,observation_digest,screen,hint_kind,hint_scope,hint_scope_id,hint_valid_until,expires_at)
		VALUES($1,$2,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10,$11,$12,$13,NULLIF($14,''),NULLIF($15,''),NULLIF($16,''),$17,$18)
		ON CONFLICT (workspace_id,channel,actor_id,source_event_id) DO NOTHING`,
		id, r.ws, r.uri, r.revision, r.text, r.run, now, r.actor, r.role, string(r.channel), event, digest, r.screen,
		r.hints.Kind, r.hints.Scope, r.hints.ScopeID, parseHintTime(r.hints), expires)
	if err != nil {
		return Ack{}, fmt.Errorf("insert feedback: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var have, status string
		var haveID string
		if err := tx.QueryRow(ctx, `SELECT f.id::text, f.observation_digest, c.status FROM feedback f
			JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE f.workspace_id=$1 AND f.channel=$2 AND f.actor_id=$3 AND f.source_event_id=$4`, r.ws, string(r.channel), r.actor, event).
			Scan(&haveID, &have, &status); err != nil {
			return Ack{}, err
		}
		if have != digest {
			return Ack{}, ErrConflict
		}
		return Ack{ID: haveID, Status: Status(status), Duplicate: true}, nil
	}
	res := Classify(Input{Observation: r.text, Screen: r.screen, Channel: r.channel, ActorID: r.actor, RunID: r.run,
		WorkspaceID: r.ws, Subject: r.subject, Hints: r.hints, Now: now})
	cls := Classification{Kind: res.Kind, Scope: res.Scope, ScopeID: res.ScopeID, ValidFrom: res.ValidFrom, ValidUntil: res.ValidUntil,
		Authority: AuthorityUnverified, Reason: res.Reason, Status: res.Status, Classifier: ClassifierDeterministic, Version: ClassifierVersion}
	if _, err := s.appendClass(ctx, tx, r.ws, id, cls); err != nil {
		return Ack{}, err
	}
	_, err = audit.Append(ctx, tx, r.ws, audit.Event{Actor: r.actor, Action: "feedback-received", ObjectType: "feedback", ObjectID: id,
		Details: map[string]any{"channel": string(r.channel), "role": r.role, "kind": string(res.Kind), "scope": string(res.Scope),
			"status": string(res.Status), "screen": r.screen}})
	if err != nil {
		return Ack{ID: id, Status: res.Status}, fmt.Errorf("audit feedback: %w", err)
	}
	return Ack{ID: id, Status: res.Status}, nil
}

// appendClass adds the next classification row. Appends are serialised per
// workspace and created_at strictly increases, so a (created_at, id) cursor
// never skips a row that commits late.
func (s Store) appendClass(ctx context.Context, tx pgx.Tx, ws, id string, c Classification) (int, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "feedback-class:"+ws); err != nil {
		return 0, fmt.Errorf("lock feedback classifications: %w", err)
	}
	var seq int
	var last *time.Time
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(seq),0)+1, (SELECT max(created_at) FROM feedback_classifications WHERE workspace_id=$1)
		FROM feedback_classifications WHERE workspace_id=$1 AND feedback_id=$2`, ws, id).Scan(&seq, &last); err != nil {
		return 0, fmt.Errorf("read classification sequence: %w", err)
	}
	at := s.now()
	if last != nil && !at.After(*last) {
		at = last.UTC().Add(time.Microsecond)
	}
	if c.ValidFrom.IsZero() {
		c.ValidFrom = at
	}
	_, err := tx.Exec(ctx, `INSERT INTO feedback_classifications(workspace_id,feedback_id,seq,kind,scope,scope_id,valid_from,valid_until,authority,
		confidence_reason,status,classifier,classifier_version,decided_by,reason_code,note,policy_owner,evidence_digest,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULLIF($14,''),$15,$16,NULLIF($17,''),$18,$19)`,
		ws, id, seq, string(c.Kind), string(c.Scope), c.ScopeID, c.ValidFrom.UTC(), c.ValidUntil, string(c.Authority), c.Reason, string(c.Status),
		string(c.Classifier), c.Version, c.DecidedBy, c.ReasonCode, c.Note, c.PolicyOwner, c.EvidenceDigest, at)
	if err != nil {
		return seq, fmt.Errorf("insert feedback classification: %w", err)
	}
	return seq, nil
}

// PublishedRelease returns the workspace's active published revision. It is the
// release the non-attempt curation path scopes feedback to.
func (s Store) PublishedRelease(ctx context.Context, workspace string) (string, error) {
	if err := s.ready(); err != nil {
		return "", err
	}
	var sha string
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id=$1`, workspace).Scan(&sha)
	})
	if err != nil {
		return sha, fmt.Errorf("read published release: %w", err)
	}
	return sha, nil
}
