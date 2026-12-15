package discovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Source drift (KF-31) is one more detector kind on the shared candidate
// machinery. It reads recorded source changes instead of experience events
// and writes ordinary learning candidates through the same grouping,
// eligibility, audit and candidate-to-gap outbox as every other kind. It has
// no write path to evidence, proposals, publication or any source: a drift
// candidate is a hypothesis that something an approved item cites has moved.
const (
	// DriftDetectorName is the checkpoint name of the drift scan.
	DriftDetectorName = "source-drift"
	// DriftTask is the task kind of every drift candidate.
	DriftTask = "source-drift"
	// DriftActor is the identity recorded on a drift signal.
	DriftActor = "source-sync"
	// DriftPage bounds the changes read per scan call.
	DriftPage = 100
)

// DriftResult reports one ScanDrift call. It carries counts only.
type DriftResult struct {
	ChangesRead int
	Skipped     int
	Unlinked    int
	// Unrelated counts the (change, item) pairs the relevance check
	// (learning.drift_relevance) found could not bear on the item: a
	// format-only change or one whose changed lines share no distinctive
	// token with it. They make no candidate.
	Unrelated         int
	CandidatesTouched int
	CandidatesCreated int
	BecameEligible    int
	More              bool
}

type driftChange struct {
	id, source, location, kind, detail string
	prevVersion, version, prevDigest   string
	digest                             string
	recorded                           time.Time
}

// ScanDrift turns recorded source changes into drift candidates for the items
// of the active release that cite the changed object. It is idempotent: a
// change attaches to a candidate once, and the checkpoint moves in the same
// transaction as the candidates, so a crash repeats at most one page.
func (s *Service) ScanDrift(ctx context.Context) (DriftResult, error) {
	var res DriftResult
	if s == nil || s.DB == nil || s.WorkspaceID == "" {
		return res, ErrNotConfigured
	}
	if !s.Settings.Enabled {
		return res, ErrDisabled
	}
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		res = DriftResult{}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "learning-drift:"+s.WorkspaceID); err != nil {
			return err
		}
		var at *time.Time
		var cursorID string
		err := tx.QueryRow(ctx, `SELECT cursor_received_at, coalesce(cursor_event_id::text,'') FROM detector_checkpoints
			WHERE workspace_id=$1 AND detector=$2 AND detector_version=$3 FOR UPDATE`, s.WorkspaceID, DriftDetectorName, learning.DetectorVersion).Scan(&at, &cursorID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		from, fromID := time.Unix(0, 0).UTC(), uuid.Nil.String()
		if at != nil {
			from, fromID = at.UTC(), cursorID
		}
		rows, err := tx.Query(ctx, `SELECT id::text, source_id, location, kind, detail, previous_version, version, previous_digest, digest, recorded_at
			FROM source_changes WHERE workspace_id=$1 AND state='recorded' AND (recorded_at, id) > ($2, $3::uuid)
			ORDER BY recorded_at, id LIMIT $4`, s.WorkspaceID, from, fromID, DriftPage)
		if err != nil {
			return err
		}
		var changes []driftChange
		for rows.Next() {
			var c driftChange
			if err := rows.Scan(&c.id, &c.source, &c.location, &c.kind, &c.detail, &c.prevVersion, &c.version, &c.prevDigest, &c.digest, &c.recorded); err != nil {
				rows.Close()
				return err
			}
			c.recorded = c.recorded.UTC()
			changes = append(changes, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(changes) == 0 {
			return nil
		}
		var releaseID, sha string
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,''), published_sha FROM workspaces WHERE id=$1`, s.WorkspaceID).Scan(&releaseID, &sha); err != nil {
			return err
		}
		touched := map[string]bool{}
		for _, c := range changes {
			res.ChangesRead++
			// A first sight of an object is not drift. A change whose content
			// is the same as before is not drift either.
			if c.kind == "upsert" && (c.prevVersion == "" || c.prevDigest == c.digest) || c.kind != "upsert" && c.prevVersion == "" {
				res.Skipped++
				continue
			}
			if releaseID == "" {
				res.Unlinked++
				continue
			}
			uris, err := affectedItems(ctx, tx, s.WorkspaceID, releaseID, c.source, c.location)
			if err != nil {
				return err
			}
			if len(uris) == 0 {
				res.Unlinked++
				continue
			}
			var prev, cur string
			var readable bool
			if s.Settings.DriftRelevance && c.kind == "upsert" {
				if prev, cur, readable, err = changeTexts(ctx, tx, s.WorkspaceID, c); err != nil {
					return err
				}
			}
			for _, uri := range uris {
				if readable {
					text, ok, err := itemText(ctx, tx, s.WorkspaceID, sha, uri)
					if err != nil {
						return err
					}
					if ok && ChangeRelevance(prev, cur, text) != RelevanceTouches {
						res.Unrelated++
						continue
					}
				}
				sig := driftSignal(c, uri, sha, now)
				g := learning.GroupBySignature([]learning.Signal{sig})[0]
				out, err := s.applyGroup(ctx, tx, g, now)
				if err != nil {
					return err
				}
				touched[g.Signature] = true
				if out.created {
					res.CandidatesCreated++
				}
				if out.eligible {
					res.BecameEligible++
				}
				if err := s.recordDrift(ctx, tx, g.Signature, c); err != nil {
					return err
				}
			}
		}
		res.CandidatesTouched = len(touched)
		last := changes[len(changes)-1]
		res.More = len(changes) == DriftPage
		if s.BeforeCommit != nil {
			if err := s.BeforeCommit(); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO detector_checkpoints(workspace_id,detector,detector_version,cursor_received_at,cursor_event_id,scans,events_scanned,last_scan_at,updated_at)
			VALUES($1,$2,$3,$4,$5::uuid,1,$6,$7,$7)
			ON CONFLICT (workspace_id,detector,detector_version) DO UPDATE SET cursor_received_at=$4,cursor_event_id=$5::uuid,
			scans=detector_checkpoints.scans+1,events_scanned=detector_checkpoints.events_scanned+$6,last_scan_at=$7,updated_at=$7`,
			s.WorkspaceID, DriftDetectorName, learning.DetectorVersion, last.recorded, last.id, len(changes), now)
		return err
	})
	if err != nil {
		return DriftResult{}, fmt.Errorf("scan drift: %w", err) // rolled back: nothing changed
	}
	return res, nil
}

// changeTexts reads the previous and the current content of a changed object
// from its snapshots, by digest. ok is false when either is not held (expired,
// purged by a revocation, never fetched) or is past MaxRelevanceBytes: the
// change is then relevant to every item that cites the object.
func changeTexts(ctx context.Context, tx pgx.Tx, workspace string, c driftChange) (previous, current string, ok bool, err error) {
	read := func(digest string) (string, bool, error) {
		if digest == "" {
			return "", false, nil
		}
		var text string
		var size int
		err := tx.QueryRow(ctx, `SELECT octet_length(content), CASE WHEN octet_length(content) <= $5 THEN content ELSE '' END
			FROM source_snapshots WHERE workspace_id=$1 AND source_id=$2 AND location=$3 AND digest=$4 AND content <> ''
			ORDER BY observed_at DESC LIMIT 1`, workspace, c.source, c.location, digest, MaxRelevanceBytes).Scan(&size, &text)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return "", false, nil
		case err != nil:
			return "", false, fmt.Errorf("read snapshot for drift relevance: %w", err)
		}
		return text, size <= MaxRelevanceBytes, nil
	}
	previous, okPrev, err := read(c.prevDigest)
	if err != nil || !okPrev {
		return "", "", false, err
	}
	current, okCur, err := read(c.digest)
	if err != nil || !okCur {
		return "", "", false, err
	}
	return previous, current, true, nil
}

// itemText is the title, description, aliases and body of an item of the
// active release, the text a change is compared with.
func itemText(ctx context.Context, tx pgx.Tx, workspace, sha, uri string) (string, bool, error) {
	var text string
	err := tx.QueryRow(ctx, `SELECT title || E'\n' || description || E'\n' || coalesce(metadata->>'aliases','') || E'\n' || body
		FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2 AND uri=$3 AND octet_length(body) <= $4`, workspace, sha, uri, MaxRelevanceBytes).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read item for drift relevance: %w", err)
	}
	return text, true, nil
}

func affectedItems(ctx context.Context, tx pgx.Tx, workspace, releaseID, source, location string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT knowledge_uri FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2 AND source_id=$3 AND location=$4
		ORDER BY knowledge_uri`, workspace, releaseID, source, location)
	if err != nil {
		return nil, fmt.Errorf("read affected items: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, err
		}
		out = append(out, uri)
	}
	return out, rows.Err()
}

func driftSignal(c driftChange, uri, sha string, now time.Time) learning.Signal {
	reason, severity := learning.ReasonSourceChanged, learning.SeverityMedium
	switch c.kind {
	case "delete":
		reason, severity = learning.ReasonSourceDeleted, learning.SeverityHigh
	case "permission-change":
		reason, severity = learning.ReasonSourcePermission, learning.SeverityHigh
	}
	return learning.Signal{
		Kind: learning.KindDrift, Reason: reason, TaskKind: DriftTask, Entity: learning.SafeEntity(uri), Release: learning.SafeRelease(sha),
		RunID: "change-" + c.id, ActorID: DriftActor, EventID: c.id, OccurredAt: now, Counted: true, Severity: severity,
	}
}

// recordDrift stores the old and new digests of a change beside the candidate
// that it evidences. The digests are content digests, not content.
func (s *Service) recordDrift(ctx context.Context, tx pgx.Tx, signature string, c driftChange) error {
	var candidate string
	err := tx.QueryRow(ctx, `SELECT candidate_id::text FROM candidate_signals WHERE workspace_id=$1 AND detector_version=$2 AND signature=$3 AND event_id=$4::uuid`,
		s.WorkspaceID, learning.DetectorVersion, signature, c.id).Scan(&candidate)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO learning_candidate_drift(workspace_id,candidate_id,change_id,source_id,location,change_kind,old_version,new_version,old_digest,new_digest,detail)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`,
		s.WorkspaceID, candidate, c.id, c.source, c.location, c.kind, c.prevVersion, c.version, c.prevDigest, c.digest, c.detail)
	if err != nil {
		return fmt.Errorf("insert candidate drift: %w", err)
	}
	return nil
}

// DriftView is the safe metadata of one change behind a drift candidate.
type DriftView struct {
	SourceID   string `json:"source_id"`
	Location   string `json:"location"`
	ChangeKind string `json:"change_kind"`
	OldVersion string `json:"old_version"`
	NewVersion string `json:"new_version"`
	OldDigest  string `json:"old_digest"`
	NewDigest  string `json:"new_digest"`
	Detail     string `json:"detail,omitempty"`
}

func driftDetails(ctx context.Context, tx pgx.Tx, workspace, candidate string) ([]DriftView, error) {
	rows, err := tx.Query(ctx, `SELECT source_id, location, change_kind, old_version, new_version, old_digest, new_digest, detail
		FROM learning_candidate_drift WHERE workspace_id=$1 AND candidate_id=$2 ORDER BY created_at, change_id LIMIT 50`, workspace, candidate)
	if err != nil {
		return nil, fmt.Errorf("read drift details: %w", err)
	}
	defer rows.Close()
	var out []DriftView
	for rows.Next() {
		var d DriftView
		if err := rows.Scan(&d.SourceID, &d.Location, &d.ChangeKind, &d.OldVersion, &d.NewVersion, &d.OldDigest, &d.NewDigest, &d.Detail); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
