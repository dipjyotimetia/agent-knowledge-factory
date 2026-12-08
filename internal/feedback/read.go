package feedback

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/jackc/pgx/v5"
)

const recordColumns = `f.id::text, f.knowledge_uri, f.revision, coalesce(f.agent_run_id,''), f.actor_id, f.actor_role, f.channel, f.source_event_id,
	f.created_at, f.expires_at, f.screen, f.content_removed_at IS NOT NULL, f.observation,
	c.seq, c.kind, c.scope, c.scope_id, c.valid_from, c.valid_until, c.authority, c.confidence_reason, c.status, c.classifier,
	c.classifier_version, coalesce(c.decided_by,''), c.reason_code, c.note, coalesce(c.policy_owner,''), c.evidence_digest, c.created_at`

func scanRecord(row pgx.Row) (Record, error) {
	var r Record
	var channel, kind, scope, authority, status, classifier string
	err := row.Scan(&r.ID, &r.KnowledgeURI, &r.Revision, &r.RunID, &r.ActorID, &r.ActorRole, &channel, &r.SourceEventID,
		&r.ReceivedAt, &r.ExpiresAt, &r.Screen, &r.ContentRemoved, &r.Observation,
		&r.Class.Seq, &kind, &scope, &r.Class.ScopeID, &r.Class.ValidFrom, &r.Class.ValidUntil, &authority, &r.Class.Reason, &status, &classifier,
		&r.Class.Version, &r.Class.DecidedBy, &r.Class.ReasonCode, &r.Class.Note, &r.Class.PolicyOwner, &r.Class.EvidenceDigest, &r.Class.CreatedAt)
	if err != nil {
		return Record{}, err
	}
	r.Channel, r.Class.Kind, r.Class.Scope = Channel(channel), Kind(kind), Scope(scope)
	r.Class.Authority, r.Class.Status, r.Class.Classifier = Authority(authority), Status(status), Classifier(classifier)
	r.ReceivedAt = r.ReceivedAt.UTC()
	return r, nil
}

// hide removes text a person must not be shown by default: text that failed the
// injection screen or whose content expired.
func (r *Record) hide() {
	if r.Screen != ScreenClean || r.ContentRemoved {
		r.Observation = ""
	}
}

// Get returns one feedback with its links. A missing object and an object of
// another workspace give the same ErrNotFound.
func (s Store) Get(ctx context.Context, workspace, id string) (Record, error) {
	if err := s.ready(); err != nil {
		return Record{}, err
	}
	var rec Record
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = scanRecord(tx.QueryRow(ctx, `SELECT `+recordColumns+` FROM feedback f
			JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE f.workspace_id=$1 AND f.id::text=$2`, workspace, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rec.Links, err = linksOf(ctx, tx, workspace, id)
		return err
	})
	if err != nil {
		return Record{}, fmt.Errorf("get feedback: %w", err)
	}
	rec.hide()
	return rec, nil
}

func linksOf(ctx context.Context, tx pgx.Tx, workspace, id string) ([]LinkView, error) {
	rows, err := tx.Query(ctx, `SELECT proposal_id::text, disposition, coalesce(gap_id::text,'') FROM proposal_feedback_links
		WHERE workspace_id=$1 AND feedback_id::text=$2 ORDER BY created_at, proposal_id LIMIT 20`, workspace, id)
	if err != nil {
		return nil, fmt.Errorf("list feedback links: %w", err)
	}
	defer rows.Close()
	var out []LinkView
	for rows.Next() {
		var l LinkView
		var d string
		if err := rows.Scan(&l.ProposalID, &d, &l.GapID); err != nil {
			return nil, err
		}
		l.Disposition = Disposition(d)
		out = append(out, l)
	}
	return out, rows.Err()
}

// Acknowledge returns the only thing a submitting agent may read: its own
// acknowledgement. Another actor's feedback, a row whose owner is unknown and
// another workspace's feedback are all ErrNotFound.
func (s Store) Acknowledge(ctx context.Context, workspace, actor, id string) (Ack, error) {
	if err := s.ready(); err != nil {
		return Ack{}, err
	}
	if actor == "" || actor == "unknown" {
		return Ack{}, ErrNotFound
	}
	var ack Ack
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT f.id::text, c.status FROM feedback f
			JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE f.workspace_id=$1 AND f.id::text=$2 AND f.actor_id=$3`, workspace, id, actor).Scan(&ack.ID, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		ack.Status = Status(status)
		return err
	})
	if err != nil {
		return ack, fmt.Errorf("acknowledge feedback: %w", err)
	}
	return ack, nil
}

// Filter narrows List. Empty fields match everything.
type Filter struct {
	Kind        Kind
	Scope       Scope
	Status      Status
	Authority   Authority
	Channel     Channel
	Disposition Disposition
	URI         string
	RunID       string
}

// Valid reports whether every set field is a known value.
func (f Filter) Valid() bool {
	return (f.Kind == "" || f.Kind.Valid()) && (f.Scope == "" || f.Scope.Valid()) && (f.Status == "" || f.Status.Valid()) &&
		(f.Authority == "" || f.Authority.Valid()) && len(f.URI) <= 500 && len(f.RunID) <= 128 &&
		(f.Channel == "" || f.Channel == ChannelMCP || f.Channel == ChannelHTTP || f.Channel == ChannelExperience || f.Channel == ChannelPRDiff ||
			f.Channel == ChannelReviewer) &&
		(f.Disposition == "" || f.Disposition == DispositionConsidered || f.Disposition == DispositionCited || f.Disposition == DispositionMerged ||
			f.Disposition == DispositionRejected || f.Disposition == DispositionSuperseded || f.Disposition == DispositionDuplicate)
}

// List pages feedback by (created_at, id), at most 100 per page, for a curator
// or reviewer. It never returns text that failed the injection screen.
func (s Store) List(ctx context.Context, workspace string, f Filter, after experience.Cursor, limit int) ([]Record, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if !f.Valid() {
		return nil, invalid("invalid_filter")
	}
	if limit <= 0 || limit > MaxListPage {
		limit = MaxListPage
	}
	at, id := time.Unix(0, 0).UTC(), "00000000-0000-0000-0000-000000000000"
	if !after.IsZero() {
		at, id = after.At.UTC(), after.ID
	}
	var out []Record
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+recordColumns+` FROM feedback f
			JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE f.workspace_id=$1 AND (f.created_at,f.id) > ($2,$3::uuid)
			  AND ($4='' OR c.kind=$4) AND ($5='' OR c.scope=$5) AND ($6='' OR c.status=$6) AND ($7='' OR c.authority=$7)
			  AND ($8='' OR f.channel=$8) AND ($9='' OR f.knowledge_uri=$9) AND ($10='' OR f.agent_run_id=$10)
			  AND ($11='' OR EXISTS(SELECT 1 FROM proposal_feedback_links l WHERE (l.workspace_id,l.feedback_id)=(f.workspace_id,f.id) AND l.disposition=$11))
			ORDER BY f.created_at, f.id LIMIT $12`,
			workspace, at, id, string(f.Kind), string(f.Scope), string(f.Status), string(f.Authority), string(f.Channel), f.URI, f.RunID,
			string(f.Disposition), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			rec, err := scanRecord(rows)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range out {
			out[i].hide()
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list feedback: %w", err)
	}
	for i := range out {
		links, lerr := s.linksFor(ctx, workspace, out[i].ID)
		if lerr != nil {
			return nil, lerr
		}
		out[i].Links = links
	}
	return out, nil
}

func (s Store) linksFor(ctx context.Context, workspace, id string) ([]LinkView, error) {
	var out []LinkView
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = linksOf(ctx, tx, workspace, id)
		return err
	})
	return out, err
}

// RecordCursor is the position of a listed record.
func RecordCursor(r Record) experience.Cursor { return experience.Cursor{At: r.ReceivedAt, ID: r.ID} }
