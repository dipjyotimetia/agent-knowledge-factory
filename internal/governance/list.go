package governance

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MaxPage is the largest page of any list.
const MaxPage = 100

// Item states, in the order they are decided.
const (
	StateServed          = "served"
	StateWithdrawn       = "withdrawn"
	StateSourceWithdrawn = "source-withdrawn"
	StateExpired         = "expired"
	StateNotYetValid     = "not-yet-valid"
	StateNarrowScope     = "narrow-scope"
	StateReviewOverdue   = "review-overdue"
)

// ItemState is the metadata-only lifecycle state of one item of the active
// release. It holds no item text.
type ItemState struct {
	URI         string `json:"uri"`
	ItemType    string `json:"type"`
	State       string `json:"state"`
	Owner       string `json:"owner,omitempty"`
	Criticality string `json:"criticality,omitempty"`
	ReviewDue   string `json:"review_due,omitempty"`
	ValidUntil  string `json:"valid_until,omitempty"`
	// Legacy is true for an item that carries no lifecycle metadata.
	Legacy   bool `json:"legacy"`
	Complete bool `json:"complete"`
}

func clampPage(n int) int {
	if n <= 0 || n > MaxPage {
		return MaxPage
	}
	return n
}

// Items lists the lifecycle state of the active release's items by URI.
func (s Store) Items(ctx context.Context, after string, limit int) ([]ItemState, error) {
	var out []ItemState
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var releaseID, sha string
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,''), published_sha FROM workspaces WHERE id=$1`, s.Workspace).Scan(&releaseID, &sha); err != nil {
			return err
		}
		if releaseID == "" {
			return ErrNoRelease
		}
		rows, err := tx.Query(ctx, `SELECT ki.uri, ki.item_type, ki.metadata->'lifecycle',
			knowledge_withdrawn(ki.workspace_id,ki.uri,ki.title,ki.description,ki.body,true),
			EXISTS (SELECT 1 FROM knowledge_source_links l WHERE l.workspace_id=ki.workspace_id AND l.release_id=$3::uuid AND l.knowledge_uri=ki.uri
			   AND NOT (l.link_state='active' AND source_access_allowed(l.workspace_id,l.source_id,l.location)))
			FROM knowledge_items ki WHERE ki.workspace_id=$1 AND ki.git_sha=$2 AND ki.approved AND ki.status='stable' AND ki.uri > $4 ORDER BY ki.uri LIMIT $5`,
			s.Workspace, sha, releaseID, after, clampPage(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st ItemState
			var raw []byte
			var withdrawn, sourceOut bool
			if err := rows.Scan(&st.URI, &st.ItemType, &raw, &withdrawn, &sourceOut); err != nil {
				return err
			}
			st.State = StateServed
			st.Legacy = len(raw) == 0
			var block lifecycle.Stored
			if !st.Legacy && json.Unmarshal(raw, &block) == nil {
				st.Owner, st.Criticality, st.ReviewDue, st.ValidUntil, st.Complete = block.Owner, block.Criticality, block.ReviewDue, block.ValidUntil, block.Complete
				st.State = windowState(block, now)
			}
			switch {
			case withdrawn:
				st.State = StateWithdrawn
			case sourceOut:
				st.State = StateSourceWithdrawn
			case st.State == StateServed && st.ReviewDue != "" && lifecycle.ReviewOverdue(st.ReviewDue, now):
				st.State = StateReviewOverdue
			}
			out = append(out, st)
		}
		return rows.Err()
	})
	return out, wrapErr("list governed items", err)
}

func windowState(b lifecycle.Stored, now time.Time) string {
	if b.Scope != lifecycle.ScopeWorkspace && b.Scope != "" {
		return StateNarrowScope
	}
	if from, ok := lifecycle.ParseTime(b.ServeFrom); ok && now.Before(from) {
		return StateNotYetValid
	}
	if until, ok := lifecycle.ParseTime(b.ServeUntil); ok && !now.Before(until) {
		return StateExpired
	}
	return StateServed
}

// ConflictView is the metadata of one conflict. Claim values are not in it.
type ConflictView struct {
	ID         string    `json:"id"`
	Signature  string    `json:"signature"`
	Status     string    `json:"status"`
	Resolution string    `json:"resolution"`
	Reason     string    `json:"reason"`
	Domain     string    `json:"domain,omitempty"`
	Entity     string    `json:"entity"`
	Predicate  string    `json:"predicate"`
	Scope      string    `json:"scope,omitempty"`
	URIs       []string  `json:"uris"`
	Targets    []string  `json:"targets,omitempty"`
	Owners     []string  `json:"owners,omitempty"`
	Claims     int       `json:"claims"`
	Policy     string    `json:"policy_version"`
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
	Reopened   int       `json:"reopened"`
}

// Conflicts lists conflicts by (first_seen, id). status is empty for every
// status, or open, acknowledged or resolved.
func (s Store) Conflicts(ctx context.Context, status, after string, limit int) ([]ConflictView, error) {
	var out []ConflictView
	if status != "" && status != "open" && status != "acknowledged" && status != "resolved" {
		return nil, ErrInvalid
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, signature, status, resolution, reason_code, domain, entity, predicate, scope, knowledge_uris, target_uris, owners,
			cardinality(claim_ids), policy_version, first_seen_at, last_seen_at, reopened FROM claim_conflicts c
			WHERE workspace_id=$1 AND ($2='' OR status=$2)
			  AND ($3='' OR (first_seen_at, id) > (SELECT first_seen_at, id FROM claim_conflicts WHERE workspace_id=$1 AND id=NULLIF($3,'')::uuid))
			ORDER BY first_seen_at, id LIMIT $4`, s.Workspace, status, after, clampPage(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c ConflictView
			if err := rows.Scan(&c.ID, &c.Signature, &c.Status, &c.Resolution, &c.Reason, &c.Domain, &c.Entity, &c.Predicate, &c.Scope, &c.URIs, &c.Targets,
				&c.Owners, &c.Claims, &c.Policy, &c.FirstSeen, &c.LastSeen, &c.Reopened); err != nil {
				return err
			}
			c.FirstSeen, c.LastSeen = c.FirstSeen.UTC(), c.LastSeen.UTC()
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, wrapErr("list conflicts", err)
}

// TaskView is a review task.
type TaskView struct {
	ID         string    `json:"id"`
	URI        string    `json:"uri"`
	Kind       string    `json:"kind"`
	State      string    `json:"state"`
	DueAt      time.Time `json:"due_at"`
	Owner      string    `json:"owner,omitempty"`
	ConflictID string    `json:"conflict_id,omitempty"`
	Overdue    bool      `json:"overdue"`
	CreatedAt  time.Time `json:"created_at"`
}

// ReviewTasks lists tasks that are not closed, by (created_at, id).
func (s Store) ReviewTasks(ctx context.Context, after string, limit int) ([]TaskView, error) {
	var out []TaskView
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, knowledge_uri, kind, state, due_at, owner, coalesce(conflict_id::text,''), created_at FROM review_tasks
			WHERE workspace_id=$1 AND state<>'closed'
			  AND ($2='' OR (created_at, id) > (SELECT created_at, id FROM review_tasks WHERE workspace_id=$1 AND id=NULLIF($2,'')::uuid))
			ORDER BY created_at, id LIMIT $3`, s.Workspace, after, clampPage(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t TaskView
			if err := rows.Scan(&t.ID, &t.URI, &t.Kind, &t.State, &t.DueAt, &t.Owner, &t.ConflictID, &t.CreatedAt); err != nil {
				return err
			}
			t.DueAt, t.CreatedAt = t.DueAt.UTC(), t.CreatedAt.UTC()
			t.Overdue = t.Kind == "review-due" && !now.Before(lifecycle.StaleAt(t.DueAt))
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, wrapErr("list review tasks", err)
}

// Acknowledge records that a person has seen a conflict or a review task. It
// changes no knowledge, opens no gap and merges nothing: the conflict stays open
// until a release removes it. kind is "conflict" or "task".
func (s Store) Acknowledge(ctx context.Context, kind, id, actor string) error {
	if _, err := uuid.Parse(id); err != nil || !actorRE.MatchString(actor) {
		return ErrInvalid
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var uri string
		var err error
		switch kind {
		case "conflict":
			err = tx.QueryRow(ctx, `UPDATE claim_conflicts SET status='acknowledged', acknowledged_by=$3, acknowledged_at=now()
				WHERE workspace_id=$1 AND id=$2::uuid AND status='open' RETURNING knowledge_uris[1]`, s.Workspace, id, actor).Scan(&uri)
		case "task":
			err = tx.QueryRow(ctx, `UPDATE review_tasks SET state='acknowledged', acknowledged_by=$3, acknowledged_at=now(), updated_at=now()
				WHERE workspace_id=$1 AND id=$2::uuid AND state='open' RETURNING knowledge_uri`, s.Workspace, id, actor).Scan(&uri)
		default:
			return ErrInvalid
		}
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			table := "claim_conflicts"
			if kind == "task" {
				table = "review_tasks"
			}
			if qerr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE workspace_id=$1 AND id=$2::uuid)`, s.Workspace, id).Scan(&exists); qerr != nil {
				return qerr
			}
			if exists {
				return nil
			}
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if kind == "conflict" {
			if _, err := recordEvent(ctx, tx, s.Workspace, s.Policy.Version(), Event{URI: uri, Kind: "conflict-acknowledged", From: "open", To: "acknowledged", Reason: "acknowledged", Actor: actor,
				Dedupe: "conflict-acknowledged:" + id}); err != nil {
				return err
			}
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: actor, Action: "knowledge-" + kind + "-acknowledged", ObjectType: "knowledge_" + kind, ObjectID: id})
		return err
	})
	return wrapErr("acknowledge "+kind, err)
}

// Metrics are low-cardinality counts. They carry no URI, run ID or user.
type Metrics struct {
	ConflictsOpen         int `json:"conflicts_open"`
	ConflictsAcknowledged int `json:"conflicts_acknowledged"`
	ConflictsEscalated    int `json:"conflicts_escalated"`
	ReviewTasksOpen       int `json:"review_tasks_open"`
	ReviewOverdue         int `json:"review_overdue"`
	WithdrawnActive       int `json:"withdrawn_active"`
	Expired               int `json:"expired"`
	LegacyIncomplete      int `json:"legacy_incomplete"`
}

// Metrics counts the lifecycle state of the workspace now.
func (s Store) Metrics(ctx context.Context) (Metrics, error) {
	var m Metrics
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status='open'), count(*) FILTER (WHERE status='acknowledged'),
			count(*) FILTER (WHERE status<>'resolved' AND resolution='escalated') FROM claim_conflicts WHERE workspace_id=$1`, s.Workspace).
			Scan(&m.ConflictsOpen, &m.ConflictsAcknowledged, &m.ConflictsEscalated); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM review_tasks WHERE workspace_id=$1 AND state<>'closed'`, s.Workspace).Scan(&m.ReviewTasksOpen); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_withdrawals WHERE workspace_id=$1 AND active`, s.Workspace).Scan(&m.WithdrawnActive); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE ki.metadata->'lifecycle'->>'review_due' IS NOT NULL AND $2 >= (ki.metadata->'lifecycle'->>'review_due')::timestamptz + interval '1 day'),
			count(*) FILTER (WHERE NOT knowledge_lifecycle_ok(ki.metadata,$2)),
			count(*) FILTER (WHERE NOT ki.metadata ? 'lifecycle' OR NOT coalesce((ki.metadata->'lifecycle'->>'complete')::boolean,false))
			FROM knowledge_items ki JOIN workspaces w ON w.id=ki.workspace_id AND w.published_sha=ki.git_sha
			WHERE ki.workspace_id=$1 AND ki.approved AND ki.status='stable'`, s.Workspace, now).
			Scan(&m.ReviewOverdue, &m.Expired, &m.LegacyIncomplete)
	})
	return m, wrapErr("governance metrics", err)
}
