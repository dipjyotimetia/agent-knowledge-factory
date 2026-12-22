package governance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ScheduleResult reports one Schedule. Counts only.
type ScheduleResult struct {
	ReleaseID string `json:"release_id"`
	Items     int    `json:"items"`
	// Truncated is set when the release has more lifecycle items than one
	// run reads. Tasks are then never closed as item-removed: an unread item
	// is not a removed one.
	Truncated   bool `json:"truncated"`
	TasksOpened int  `json:"tasks_opened"`
	TasksClosed int  `json:"tasks_closed"`
	ReviewDue   int  `json:"review_due"`
	Overdue     int  `json:"overdue"`
	Expired     int  `json:"expired"`
	EventsAdded int  `json:"events_added"`
}

// Schedule is the lifecycle scheduler. It reads the active release and the
// trusted clock, and then:
//
//   - opens a review task for each item whose review_due is within the lead
//     time (default 14 days) and for each item that is already overdue;
//   - records the instant an item stopped being served because valid_until or
//     the stale policy ended it. The read paths already deny it from that
//     instant, so recording it is audit and never the control;
//   - closes a review task only when the active release shows a later review
//     date and a human review inside the task window, or the item is gone.
//
// last_reviewed is never written here. It changes only when a human
// verification event appears in Git. The scheduler is idempotent: every task
// and event has a stable key.
func (s Store) Schedule(ctx context.Context) (ScheduleResult, error) {
	var res ScheduleResult
	now := s.now()
	version := s.Policy.Version()
	lead := s.Policy.Lead()
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var releaseID, sha string
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,''), published_sha FROM workspaces WHERE id=$1 FOR SHARE`, s.Workspace).Scan(&releaseID, &sha); err != nil {
			return err
		}
		if releaseID == "" {
			return ErrNoRelease
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "governance-schedule:"+s.Workspace); err != nil {
			return err
		}
		res.ReleaseID = releaseID
		rows, err := tx.Query(ctx, `SELECT uri, metadata->'lifecycle' FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2 AND approved AND status='stable'
			AND metadata ? 'lifecycle' ORDER BY uri LIMIT $3`, s.Workspace, sha, s.limit()+1)
		if err != nil {
			return err
		}
		current := map[string]lifecycle.Stored{}
		read := 0
		for rows.Next() {
			var uri string
			var raw []byte
			if err := rows.Scan(&uri, &raw); err != nil {
				rows.Close()
				return err
			}
			if read >= s.limit() {
				res.Truncated = true
				break
			}
			read++
			var st lifecycle.Stored
			if json.Unmarshal(raw, &st) == nil {
				current[uri] = st
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		res.Items = len(current)
		event := func(ev Event) error {
			wrote, err := recordEvent(ctx, tx, s.Workspace, version, ev)
			if wrote {
				res.EventsAdded++
			}
			return err
		}
		for uri, st := range current {
			if st.ReviewDue != "" {
				due, ok := lifecycle.ParseTime(st.ReviewDue)
				if ok {
					overdue := !now.Before(lifecycle.StaleAt(due))
					if overdue || lifecycle.ReviewSoon(due, now, lead) {
						tag, err := tx.Exec(ctx, `INSERT INTO review_tasks(workspace_id,id,knowledge_uri,kind,state,due_at,owner,release_id,dedupe_key)
							VALUES($1,$2,$3,'review-due','open',$4,$5,$6,$7) ON CONFLICT (workspace_id, dedupe_key) DO NOTHING`,
							s.Workspace, uuid.NewString(), uri, due, st.Owner, releaseID, "review-due:"+uri+":"+st.ReviewDue)
						if err != nil {
							return err
						}
						res.TasksOpened += int(tag.RowsAffected())
						if overdue {
							res.Overdue++
							if err := event(Event{URI: uri, Kind: "review-overdue", From: "served", To: "overdue", Reason: "review-overdue", Actor: ActorScheduler, ReleaseID: releaseID,
								Dedupe: "review-overdue:" + uri + ":" + st.ReviewDue}); err != nil {
								return err
							}
						} else {
							res.ReviewDue++
							if err := event(Event{URI: uri, Kind: "review-due", From: "served", To: "review-due", Reason: "review-lead", Actor: ActorScheduler, ReleaseID: releaseID,
								Dedupe: "review-due:" + uri + ":" + st.ReviewDue}); err != nil {
								return err
							}
						}
					}
				}
			}
			if st.ServeUntil != "" {
				if until, ok := lifecycle.ParseTime(st.ServeUntil); ok && !now.Before(until) {
					reason := "review-stale"
					if vu, ok := lifecycle.ParseTime(st.ValidUntil); st.ValidUntil != "" && ok && !now.Before(vu) {
						reason = "valid-until"
					}
					res.Expired++
					if err := event(Event{URI: uri, Kind: "expired", From: "served", To: "denied", Reason: reason, Actor: ActorScheduler, ReleaseID: releaseID,
						Dedupe: "expired:" + uri + ":" + st.ServeUntil}); err != nil {
						return err
					}
				}
			}
		}
		closed, err := s.closeTasks(ctx, tx, current, res.Truncated, version, releaseID, lead)
		res.TasksClosed = closed
		return err
	})
	return res, wrapErr("governance schedule", err)
}

func (s Store) closeTasks(ctx context.Context, tx pgx.Tx, current map[string]lifecycle.Stored, truncated bool, version, releaseID string, lead time.Duration) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, knowledge_uri, due_at FROM review_tasks WHERE workspace_id=$1 AND kind='review-due' AND state<>'closed' ORDER BY created_at, id LIMIT 1000`, s.Workspace)
	if err != nil {
		return 0, err
	}
	type task struct {
		id, uri string
		due     time.Time
	}
	var tasks []task
	for rows.Next() {
		var t task
		if err := rows.Scan(&t.id, &t.uri, &t.due); err != nil {
			rows.Close()
			return 0, err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	closed := 0
	for _, t := range tasks {
		st, present := current[t.uri]
		reason := ""
		switch {
		case !present && truncated:
			// Not read in this run, so not known to be removed.
		case !present:
			reason = "item-removed"
		default:
			newDue, ok1 := lifecycle.ParseTime(st.ReviewDue)
			reviewed, ok2 := lifecycle.ParseTime(st.LastReviewed)
			if ok1 && ok2 && newDue.After(t.due) && !reviewed.Before(t.due.Add(-lead)) {
				reason = "reviewed"
			}
		}
		if reason == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE review_tasks SET state='closed', closed_at=now(), close_reason=$3, updated_at=now() WHERE workspace_id=$1 AND id=$2::uuid`,
			s.Workspace, t.id, reason); err != nil {
			return closed, err
		}
		if _, err := recordEvent(ctx, tx, s.Workspace, version, Event{URI: t.uri, Kind: "review-task-closed", From: "open", To: "closed", Reason: reason,
			Actor: ActorScheduler, ReleaseID: releaseID, Dedupe: "review-task-closed:" + t.id}); err != nil {
			return closed, err
		}
		closed++
	}
	return closed, nil
}
