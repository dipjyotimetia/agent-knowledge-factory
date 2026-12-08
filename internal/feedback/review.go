package feedback

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/jackc/pgx/v5"
)

// Reviewer is an authenticated person acting on feedback. Role is reviewer for
// the HTTP API and operator for the local CLI, whose actor ID comes from the
// trusted config. There is no default reviewer.
type Reviewer struct {
	WorkspaceID string
	ActorID     string
	Role        string
}

// RoleOperator is the audited role of the local operator CLI.
const RoleOperator = "operator"

func (r Reviewer) valid() bool {
	return domain.ValidClientActorID(r.ActorID) && (r.Role == auth.RoleReviewer || r.Role == RoleOperator) && r.WorkspaceID != ""
}

func (r Reviewer) classifier() Classifier {
	if r.Role == RoleOperator {
		return ClassifierOperator
	}
	return ClassifierReviewer
}

// Decision is a reviewer's classification. Attest records reviewer-attested
// authority. An attestation is a lead for the curator, not publication
// authority: nothing here makes a statement publishable, and the role does not
// raise any other feedback.
type Decision struct {
	Kind       Kind
	Scope      Scope
	ScopeID    string
	ValidUntil *time.Time
	Attest     bool
	// ReasonCode is required and is a short stable code such as
	// workspace-shareable, duplicate or not-actionable.
	ReasonCode  string
	Note        string
	PolicyOwner string
}

// ReasonWorkspaceShareable is the explicit approval that lets team-scoped
// content widen to the workspace.
const ReasonWorkspaceShareable = "workspace-shareable"

// Decide appends a reviewer classification. It checks every rule in the
// classification contract: durable kinds need clean, retained text; a temporary
// exception needs an expiry and a named owner; a team observation reaches the
// workspace only with the shareable approval.
func (s Store) Decide(ctx context.Context, who Reviewer, id string, d Decision) (Record, error) {
	if err := s.ready(); err != nil {
		return Record{}, err
	}
	if !who.valid() {
		return Record{}, ErrForbidden
	}
	if !d.Kind.Valid() || !d.Scope.Valid() || !reasonPattern.MatchString(d.ReasonCode) || len(d.Note) > 200 {
		return Record{}, invalid(CodeInvalidDecision)
	}
	err := s.DB.WithWorkspace(ctx, who.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		locked, err := s.lockCurrent(ctx, tx, who.WorkspaceID, id)
		if err != nil {
			return err
		}
		cur := locked.cur
		if d.Kind.Durable() && (locked.screen != ScreenClean || locked.removed) {
			return invalid(CodeInvalidDecision)
		}
		now := s.now()
		next := Classification{Kind: d.Kind, Scope: d.Scope, Authority: cur.Authority, Status: StatusClassified, Classifier: who.classifier(),
			Version: ClassifierVersion, DecidedBy: who.ActorID, ReasonCode: d.ReasonCode, Note: d.Note, ValidFrom: now, ValidUntil: d.ValidUntil,
			Reason: "decision:" + d.ReasonCode, PolicyOwner: d.PolicyOwner, EvidenceDigest: cur.EvidenceDigest}
		if err := scopeFor(&next, d, who.WorkspaceID, locked.runID, locked.actor); err != nil {
			return err
		}
		if cur.Scope == ScopeTeam && next.Scope == ScopeWorkspace && d.ReasonCode != ReasonWorkspaceShareable {
			return invalid(CodeInvalidDecision)
		}
		if d.Kind != cur.Kind || next.Scope != cur.Scope {
			// A changed meaning voids any earlier attestation or proof.
			next.Authority, next.EvidenceDigest = AuthorityUnverified, ""
		}
		if d.Attest {
			next.Authority = AuthorityReviewerAttested
		}
		if next.ValidUntil != nil && !next.ValidUntil.After(now) {
			next.Status = StatusExpired
			u := now.Add(time.Microsecond)
			next.ValidUntil = &u
		}
		if next.Kind == KindTemporaryException {
			if next.ValidUntil == nil || !domain.ValidActorID(d.PolicyOwner) {
				return invalid(CodeInvalidDecision)
			}
		}
		if _, err := s.appendClass(ctx, tx, who.WorkspaceID, id, next); err != nil {
			return err
		}
		if err := s.reconcile(ctx, tx, who.WorkspaceID, id, now); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, who.WorkspaceID, audit.Event{Actor: who.ActorID, Action: "feedback-classified", ObjectType: "feedback", ObjectID: id,
			Details: map[string]any{"role": who.Role, "kind": string(next.Kind), "scope": string(next.Scope), "authority": string(next.Authority),
				"reason_code": d.ReasonCode}})
		return err
	})
	if err != nil {
		return Record{}, fmt.Errorf("decide feedback: %w", err)
	}
	return s.Get(ctx, who.WorkspaceID, id)
}

func scopeFor(c *Classification, d Decision, workspace, runID, actor string) error {
	switch d.Scope {
	case ScopeWorkspace:
		c.ScopeID = workspace
	case ScopeActor:
		c.ScopeID = actor
		if d.ScopeID != "" && d.ScopeID != actor {
			return invalid(CodeInvalidDecision)
		}
	case ScopeTeam:
		if !teamPattern.MatchString(d.ScopeID) {
			return invalid(CodeInvalidDecision)
		}
		c.ScopeID = d.ScopeID
	case ScopeTask:
		c.ScopeID = firstNonEmpty(d.ScopeID, runID)
		if c.ScopeID == "" || len(c.ScopeID) > 128 {
			return invalid(CodeInvalidDecision)
		}
	}
	return nil
}

// Dismiss closes an observation so it is never offered again. It is final
// unless a reviewer classifies it again.
func (s Store) Dismiss(ctx context.Context, who Reviewer, id, reasonCode, note string) (Record, error) {
	if err := s.ready(); err != nil {
		return Record{}, err
	}
	if !who.valid() {
		return Record{}, ErrForbidden
	}
	if !reasonPattern.MatchString(reasonCode) || len(note) > 200 {
		return Record{}, invalid(CodeInvalidDecision)
	}
	err := s.DB.WithWorkspace(ctx, who.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		locked, err := s.lockCurrent(ctx, tx, who.WorkspaceID, id)
		if err != nil {
			return err
		}
		cur := locked.cur
		if cur.Status == StatusDismissed {
			return nil
		}
		next := cur
		next.Status, next.Classifier, next.Version = StatusDismissed, who.classifier(), ClassifierVersion
		next.DecidedBy, next.ReasonCode, next.Note, next.Reason = who.ActorID, reasonCode, note, "dismissed:"+reasonCode
		next.ValidFrom = s.now()
		if cur.ValidUntil != nil && !cur.ValidUntil.After(next.ValidFrom) {
			next.ValidUntil = nil
		}
		if _, err := s.appendClass(ctx, tx, who.WorkspaceID, id, next); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, who.WorkspaceID, audit.Event{Actor: who.ActorID, Action: "feedback-dismissed", ObjectType: "feedback", ObjectID: id,
			Details: map[string]any{"role": who.Role, "reason_code": reasonCode}})
		return err
	})
	if err != nil {
		return Record{}, fmt.Errorf("dismiss feedback: %w", err)
	}
	return s.Get(ctx, who.WorkspaceID, id)
}

// lockedFeedback is a locked feedback row: its current classification and the
// fields a decision needs.
type lockedFeedback struct {
	cur     Classification
	screen  string
	removed bool
	runID   string
	actor   string
}

// lockCurrent locks the feedback row and returns its current classification
// and the fields a decision needs. A missing or foreign id is ErrNotFound.
func (s Store) lockCurrent(ctx context.Context, tx pgx.Tx, ws, id string) (lockedFeedback, error) {
	var l lockedFeedback
	cur := &l.cur
	var kind, scope, authority, status, classifier string
	var owner *string
	err := tx.QueryRow(ctx, `SELECT f.screen, f.content_removed_at IS NOT NULL, coalesce(f.agent_run_id,''), f.actor_id,
		c.seq, c.kind, c.scope, c.scope_id, c.valid_from, c.valid_until, c.authority, c.confidence_reason, c.status, c.classifier,
		c.classifier_version, coalesce(c.decided_by,''), c.reason_code, c.note, c.policy_owner, c.evidence_digest
		FROM feedback f JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
		WHERE f.workspace_id=$1 AND f.id::text=$2 FOR NO KEY UPDATE OF f`, ws, id).
		Scan(&l.screen, &l.removed, &l.runID, &l.actor, &cur.Seq, &kind, &scope, &cur.ScopeID, &cur.ValidFrom, &cur.ValidUntil, &authority, &cur.Reason, &status,
			&classifier, &cur.Version, &cur.DecidedBy, &cur.ReasonCode, &cur.Note, &owner, &cur.EvidenceDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedFeedback{}, ErrNotFound
	}
	if err != nil {
		return lockedFeedback{}, fmt.Errorf("lock feedback: %w", err)
	}
	cur.Kind, cur.Scope, cur.Authority, cur.Status, cur.Classifier = Kind(kind), Scope(scope), Authority(authority), Status(status), Classifier(classifier)
	if owner != nil {
		cur.PolicyOwner = *owner
	}
	return l, nil
}

// reconcile moves the current status to what the links and the validity window
// say: linked while a proposal cites it, classified again when none does,
// expired when the window closed. It writes a system row only when something
// changes and never changes authority.
func (s Store) reconcile(ctx context.Context, tx pgx.Tx, ws, id string, now time.Time) error {
	locked, err := s.lockCurrent(ctx, tx, ws, id)
	if err != nil {
		return err
	}
	cur := locked.cur
	if cur.Status == StatusDismissed || cur.Status == StatusExpired || cur.Status == StatusNew {
		return nil
	}
	want := cur.Status
	reason := ""
	if cur.ValidUntil != nil && !cur.ValidUntil.After(now) {
		want, reason = StatusExpired, "validity-elapsed"
	} else {
		var active bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM proposal_feedback_links WHERE workspace_id=$1 AND feedback_id::text=$2 AND disposition='cited')`,
			ws, id).Scan(&active); err != nil {
			return err
		}
		switch {
		case active && cur.Status == StatusClassified:
			want, reason = StatusLinked, "proposal-cites"
		case !active && cur.Status == StatusLinked:
			want, reason = StatusClassified, "proposal-released"
		}
	}
	if want == cur.Status {
		return nil
	}
	next := cur
	next.Status, next.Classifier, next.Version, next.Reason = want, ClassifierSystem, ClassifierVersion, "system:"+reason
	next.ValidFrom = cur.ValidFrom
	if want == StatusExpired {
		next.Classifier = ClassifierRetention
	}
	_, err = s.appendClass(ctx, tx, ws, id, next)
	return err
}

// ExpireDue marks classified feedback whose validity window closed as expired.
// Readers already treat such feedback as expired without waiting for this
// sweep, so a late sweep never makes an exception usable.
func (s Store) ExpireDue(ctx context.Context, workspace string) (int, error) {
	if err := s.ready(); err != nil {
		return 0, err
	}
	n := 0
	for {
		var ids []string
		err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT c.feedback_id::text FROM feedback_current c WHERE c.workspace_id=$1
				AND c.status IN ('classified','linked') AND c.valid_until IS NOT NULL AND c.valid_until <= $2
				ORDER BY c.feedback_id LIMIT 50`, workspace, s.now())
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
		if err != nil {
			return n, fmt.Errorf("select expired feedback: %w", err)
		}
		if len(ids) == 0 {
			return n, nil
		}
		err = s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
			for _, id := range ids {
				if err := s.reconcile(ctx, tx, workspace, id, s.now()); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return n, fmt.Errorf("reconcile expired feedback: %w", err)
		}
		n += len(ids)
		if len(ids) < 50 {
			return n, nil
		}
	}
}
