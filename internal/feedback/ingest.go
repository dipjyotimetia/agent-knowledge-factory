package feedback

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/jackc/pgx/v5"
)

// MaxRefsPerEvent bounds the feedback rows one correction event produces.
const MaxRefsPerEvent = 3

// IngestResult counts the work of one ingestion call. It carries no text.
type IngestResult struct {
	Events    int `json:"events"`
	Created   int `json:"created"`
	Duplicate int `json:"duplicate"`
	Skipped   int `json:"skipped"`
	Withheld  int `json:"withheld"`
}

// IngestCorrections turns human.corrected experience events that kept their
// text into feedback. Each event yields up to three rows, one per knowledge
// reference, with source_event_id set to the event ID (and ID#n for the
// others), so a replayed page, a retry or a second consumer creates nothing
// new. The actor is the event's owner. The text was already sanitised by
// ingestion and is sanitised and screened again here.
func (s Store) IngestCorrections(ctx context.Context, workspace string, events []experience.StoredEvent) (IngestResult, error) {
	var res IngestResult
	if err := s.ready(); err != nil {
		return res, err
	}
	seen := map[string]bool{}
	for _, ev := range events {
		if ev.Type != experience.TypeHumanCorrected || seen[ev.ID] {
			continue
		}
		seen[ev.ID] = true
		res.Events++
		if ev.CorrectionText == "" {
			res.Skipped++
			continue
		}
		text, screen, _, err := sanitise(ev.CorrectionText)
		if err != nil {
			res.Withheld++
			continue
		}
		// Refs are pinned to what the run had observed by the time of the
		// event, so a later retrieval cannot change what this event maps to.
		refs, err := s.runRefs(ctx, workspace, ev.RunID, ev.OccurredAt)
		if err != nil {
			return res, err
		}
		refs = mergeRefs(ev.Refs, refs)
		if len(refs) == 0 {
			res.Skipped++
			continue
		}
		n := 0
		for _, ref := range refs {
			if n == MaxRefsPerEvent {
				break
			}
			if !uriPattern.MatchString(ref.URI) {
				continue
			}
			release := ref.ReleaseSHA
			if !releasePattern.MatchString(release) {
				release = "unknown"
			}
			event := ev.ID
			if n > 0 {
				event = ev.ID + "#" + strconv.Itoa(n)
			}
			n++
			expires := ev.ExpiresAt.UTC()
			row := newRow{ws: workspace, uri: ref.URI, revision: release, run: ev.RunID, actor: ev.ActorID, role: auth.RoleAgent,
				channel: ChannelExperience, event: event, text: text, screen: screen, createdAt: ev.ReceivedAt.UTC(), expiresAt: &expires, trusted: true}
			var ack Ack
			err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
				var err error
				ack, err = s.insert(ctx, tx, row)
				return err
			})
			if errors.Is(err, ErrConflict) {
				// The key exists with different content, for instance a link that
				// arrived late. The event is already ingested, and one poison row
				// must not stall the scan.
				res.Duplicate++
				continue
			}
			if err != nil {
				return res, err
			}
			if ack.Duplicate {
				res.Duplicate++
			} else {
				res.Created++
			}
		}
		if n == 0 {
			res.Skipped++
		}
	}
	return res, nil
}

// runRefs returns the knowledge a run cited, as learning discovery reads it: the used
// references when there are any, otherwise the retrieved ones, one per URI at
// its latest release, sorted, at most MaxRefsPerEvent. A correction event does
// not carry references itself.
func (s Store) runRefs(ctx context.Context, workspace, run string, at time.Time) ([]experience.KnowledgeRef, error) {
	links, err := experience.Store{DB: s.DB}.ListLinks(ctx, workspace, experience.LinkFilter{RunID: run, ObservedUntil: at}, 100)
	if err != nil {
		return nil, err
	}
	pick := func(kind string) []experience.KnowledgeRef {
		seen := map[string]bool{}
		var out []experience.KnowledgeRef
		for _, l := range links {
			if l.Kind == kind && !seen[l.URI] {
				seen[l.URI] = true
				out = append(out, experience.KnowledgeRef{URI: l.URI, ReleaseSHA: l.ReleaseSHA})
			}
		}
		return out
	}
	refs := pick("used")
	if len(refs) == 0 {
		refs = pick("retrieved")
	}
	return refs, nil
}

func mergeRefs(own, run []experience.KnowledgeRef) []experience.KnowledgeRef {
	seen := map[string]bool{}
	var out []experience.KnowledgeRef
	for _, r := range append(append([]experience.KnowledgeRef(nil), own...), run...) {
		if !seen[r.URI] {
			seen[r.URI] = true
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b experience.KnowledgeRef) int { return cmp.Compare(a.URI, b.URI) })
	return out
}

// Discovery adapts the store to the learning discovery scanner. It is the only
// way experience-derived and PR-derived feedback reach the shared
// candidate-to-gap mechanism.
type Discovery struct {
	Store     Store
	Workspace string
	// Model is the optional bounded classifier. Nil, or a policy that is not
	// fully enabled, means no text ever leaves the process.
	Model       ModelClassifier
	ModelPolicy ModelPolicy
}

// Maintain runs the periodic feedback upkeep: it expires closed validity
// windows and gives queued unknown feedback to the optional model classifier,
// within its call budget. A failure leaves items queued, never discarded.
func (d Discovery) Maintain(ctx context.Context) error {
	if _, err := d.Store.ExpireDue(ctx, d.Workspace); err != nil {
		return fmt.Errorf("expire feedback: %w", err)
	}
	_, err := d.Store.ClassifyPending(ctx, d.Workspace, d.Model, d.ModelPolicy)
	if err != nil {
		return fmt.Errorf("classify pending feedback: %w", err)
	}
	return nil
}

// CorrectionClasses ensures feedback exists for the correction events of a
// scanned page and reports, per event, whether its feedback is a durable
// correction. An event without stored text has no entry.
func (d Discovery) CorrectionClasses(ctx context.Context, events []experience.StoredEvent) (map[string]learning.CorrectionClass, error) {
	var ids []string
	for _, ev := range events {
		if ev.Type == experience.TypeHumanCorrected {
			ids = append(ids, ev.ID)
		}
	}
	out := map[string]learning.CorrectionClass{}
	if len(ids) == 0 {
		return out, nil
	}
	if _, err := d.Store.IngestCorrections(ctx, d.Workspace, events); err != nil {
		return nil, err
	}
	now := d.Store.now()
	err := d.Store.DB.WithWorkspace(ctx, d.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT split_part(f.source_event_id,'#',1), c.kind, c.scope, c.status, c.valid_from, c.valid_until
			FROM feedback f JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE f.workspace_id=$1 AND f.channel='experience' AND split_part(f.source_event_id,'#',1) = ANY($2::text[])`, d.Workspace, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var event, kind, scope, status string
			var from time.Time
			var until *time.Time
			if err := rows.Scan(&event, &kind, &scope, &status, &from, &until); err != nil {
				return err
			}
			c := Classification{Kind: Kind(kind), Scope: Scope(scope), Status: Status(status), ValidFrom: from, ValidUntil: until}
			if c.Learnable(now) {
				out[event] = learning.ClassDurable
			} else if out[event] != learning.ClassDurable {
				out[event] = learning.ClassLocal
			}
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("read correction classes: %w", err)
	}
	return out, nil
}

// StreamCursor is the position in the classification history.
type StreamCursor = experience.Cursor

// NextFacts returns classified, learnable, non-experience feedback whose
// current classification was written after the cursor, in (created_at, id)
// order. Experience-derived feedback is counted from its events, unless a
// reviewer attested it, in which case it arrives here. A reclassification
// writes a new row and so surfaces again, and the scanner deduplicates by ID.
func (d Discovery) NextFacts(ctx context.Context, after StreamCursor, limit int) ([]learning.FeedbackFact, StreamCursor, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	at, id := time.Unix(0, 0).UTC(), "00000000-0000-0000-0000-000000000000"
	if !after.IsZero() {
		at, id = after.At.UTC(), after.ID
	}
	var facts []learning.FeedbackFact
	next := after
	now := d.Store.now()
	err := d.Store.DB.WithWorkspace(ctx, d.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT f.id::text, coalesce(f.agent_run_id,''), f.actor_id, f.knowledge_uri, f.revision, f.created_at,
			c.created_at, c.kind, c.scope, c.status, c.valid_from, c.valid_until, c.authority, f.channel, f.screen, f.content_removed_at IS NOT NULL
			FROM feedback_current c JOIN feedback f ON (f.workspace_id,f.id)=(c.workspace_id,c.feedback_id)
			WHERE c.workspace_id=$1 AND (c.created_at,c.feedback_id) > ($2,$3::uuid)
			ORDER BY c.created_at, c.feedback_id LIMIT $4`, d.Workspace, at, id, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f learning.FeedbackFact
			var classAt, from time.Time
			var kind, scope, status, authority, channel, screen string
			var until *time.Time
			var removed bool
			if err := rows.Scan(&f.ID, &f.RunID, &f.ActorID, &f.URI, &f.Release, &f.Observed, &classAt, &kind, &scope, &status, &from, &until,
				&authority, &channel, &screen, &removed); err != nil {
				return err
			}
			next = StreamCursor{At: classAt.UTC(), ID: f.ID}
			c := Classification{Kind: Kind(kind), Scope: Scope(scope), Status: Status(status), ValidFrom: from, ValidUntil: until}
			if screen != ScreenClean || removed || !c.Learnable(now) {
				continue
			}
			if Channel(channel) == ChannelExperience && Authority(authority) != AuthorityReviewerAttested {
				continue
			}
			if !runPattern.MatchString(f.RunID) {
				f.RunID = "feedback-" + strings.ReplaceAll(f.ID, "-", "")[:24]
			}
			facts = append(facts, f)
		}
		return rows.Err()
	})
	if err != nil {
		return facts, next, fmt.Errorf("read feedback facts: %w", err)
	}
	return facts, next, nil
}

// IngestCheckpoint is the checkpoint name of the standalone ingestion cursor.
const IngestCheckpoint = "feedback-ingest"

// Sync reads experience events after the stored cursor and ingests their
// corrections, at most maxPages pages of 100. Each page's feedback and the
// cursor move commit separately but the insert is idempotent per event ID, so
// a crash or a second consumer never duplicates. It exists so feedback is
// stored even when discovery is off.
func (s Store) Sync(ctx context.Context, exp experience.Store, workspace string, maxPages int) (IngestResult, error) {
	var total IngestResult
	if err := s.ready(); err != nil {
		return total, err
	}
	if maxPages < 1 || maxPages > 50 {
		maxPages = 10
	}
	var cursor experience.Cursor
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var at *time.Time
		var id string
		err := tx.QueryRow(ctx, `SELECT cursor_received_at, coalesce(cursor_event_id::text,'') FROM detector_checkpoints
			WHERE workspace_id=$1 AND detector=$2 AND detector_version=1`, workspace, IngestCheckpoint).Scan(&at, &id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err == nil && at != nil {
			cursor = experience.Cursor{At: at.UTC(), ID: id}
		}
		return err
	})
	if err != nil {
		return total, fmt.Errorf("read feedback ingest cursor: %w", err)
	}
	for range maxPages {
		events, err := exp.ListEvents(ctx, workspace, cursor, 100, experience.EventFilter{})
		if err != nil {
			return total, fmt.Errorf("list experience events: %w", err)
		}
		if len(events) == 0 {
			return total, nil
		}
		res, err := s.IngestCorrections(ctx, workspace, events)
		if err != nil {
			return total, err
		}
		total.Events += res.Events
		total.Created += res.Created
		total.Duplicate += res.Duplicate
		total.Skipped += res.Skipped
		total.Withheld += res.Withheld
		cursor = experience.EventCursor(events[len(events)-1])
		now := s.now()
		err = s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO detector_checkpoints(workspace_id,detector,detector_version,cursor_received_at,cursor_event_id,scans,events_scanned,last_scan_at,updated_at)
				VALUES($1,$2,1,$3,$4::uuid,1,$5,$6,$6)
				ON CONFLICT (workspace_id,detector,detector_version) DO UPDATE SET cursor_received_at=$3, cursor_event_id=$4::uuid,
				scans=detector_checkpoints.scans+1, events_scanned=detector_checkpoints.events_scanned+$5, last_scan_at=$6, updated_at=$6`,
				workspace, IngestCheckpoint, cursor.At.UTC(), cursor.ID, len(events), now)
			return err
		})
		if err != nil {
			return total, fmt.Errorf("save feedback ingest cursor: %w", err)
		}
		if len(events) < 100 {
			return total, nil
		}
	}
	return total, nil
}
