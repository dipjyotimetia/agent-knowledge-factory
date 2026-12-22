package sources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Revocation kinds, as stored in revocation_events.kind.
const (
	KindSourceDenied          = "source-denied"
	KindPermissionChange      = "permission-change"
	KindDeleted               = "deleted"
	KindShareabilityWithdrawn = "shareability-withdrawn"
	KindSourceRemoved         = "source-removed"
	KindOperator              = "operator"
)

var reasonPattern = regexp.MustCompile(`^[a-z0-9-]{2,48}$`)

// RevokeRequest withdraws trust from a source or from one object in it.
type RevokeRequest struct {
	SourceID string
	// Location is empty for the whole source.
	Location string
	Kind     string
	Reason   string
	Actor    string
	// Purge empties retained snapshot bodies of the source or object.
	Purge bool
}

// RevokeResult describes what a revocation did. It holds no content.
type RevokeResult struct {
	EventID           string `json:"event_id"`
	NoChange          bool   `json:"no_change"`
	AffectedItems     int    `json:"affected_items"`
	LinksComplete     bool   `json:"links_complete"`
	Held              bool   `json:"held"`
	RetrievalDisabled bool   `json:"retrieval_disabled"`
	Purged            int    `json:"purged"`
	GenerationAfter   int64  `json:"generation_after"`
}

// RevokeTx withdraws trust inside the caller's transaction, so a revocation
// commits together with the observation that caused it.
//
// What it does, in order, under the workspace row lock that promotion also
// takes:
//  1. A whole-source revocation sets the source's access state to deny, which
//     the shared decision function reads. A single-object revocation marks the
//     object's links revoked, permanently, for every release that has them.
//  2. It counts the items of the active release that cite the source. If the
//     active release has no manifest it cannot identify the affected items,
//     so it holds the workspace and disables retrieval rather than guessing.
//     It never builds a manifest after the fact.
//  3. It increments the publication generation, which fences every staged
//     promotion that was validated before the revocation.
//  4. It purges retained snapshot bodies when asked, and rejects the
//     provenance links of gaps that rested on them.
//  5. It appends a revocation event and an audit record.
//
// Nothing here reads Git and nothing re-serves old content.
func RevokeTx(ctx context.Context, tx pgx.Tx, workspace string, req RevokeRequest) (RevokeResult, error) {
	res, err := revokeTx(ctx, tx, workspace, req)
	if err != nil {
		return res, fmt.Errorf("revoke source: %w", err)
	}
	return res, nil
}

func revokeTx(ctx context.Context, tx pgx.Tx, workspace string, req RevokeRequest) (RevokeResult, error) {
	var res RevokeResult
	if req.SourceID == "" || !reasonPattern.MatchString(req.Reason) || req.Actor == "" {
		return res, errors.New("invalid revocation request")
	}
	var generation int64
	var held, unavailable bool
	var releaseID, sha string
	if err := tx.QueryRow(ctx, `SELECT publication_generation, publication_hold, retrieval_unavailable, coalesce(active_release_id::text,''), published_sha
		FROM workspaces WHERE id=$1 FOR UPDATE`, workspace).Scan(&generation, &held, &unavailable, &releaseID, &sha); err != nil {
		return res, err
	}
	var registered bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_connections WHERE workspace_id=$1 AND source_id=$2)`, workspace, req.SourceID).Scan(&registered); err != nil {
		return res, err
	}
	if !registered {
		return res, ErrUnknownSource
	}
	eventID := uuid.NewString()
	if req.Location == "" {
		if req.Kind == KindOperator && slices.Contains(automatedDenyReasons, req.Reason) {
			// An operator revocation must stay distinguishable from one a
			// later successful check may lift.
			return res, errors.New("invalid revocation request: reason code is reserved for automatic revocations")
		}
		var current, currentReason string
		err := tx.QueryRow(ctx, `SELECT state, reason_code FROM source_access_state WHERE workspace_id=$1 AND source_id=$2`, workspace, req.SourceID).Scan(&current, &currentReason)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return res, err
		}
		reason := req.Reason
		if err == nil && operatorHeld(current, currentReason) && req.Kind != KindOperator {
			// An automatic revocation on top of an operator's keeps the
			// operator's reason, so the denial stays operator-held.
			reason = currentReason
		}
		if err == nil && current == "deny" && req.Kind != KindSourceRemoved && req.Kind != KindShareabilityWithdrawn && req.Kind != KindOperator && !req.Purge {
			res.NoChange, res.GenerationAfter = true, generation
			return res, nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO source_access_state(workspace_id,source_id,state,reason_code,proof,checked_at,expires_at,version,updated_at)
			VALUES($1,$2,'deny',$3,'none',clock_timestamp(),clock_timestamp(),1,clock_timestamp())
			ON CONFLICT (workspace_id,source_id) DO UPDATE SET state='deny',reason_code=$3,checked_at=clock_timestamp(),expires_at=clock_timestamp(),
			version=source_access_state.version+1,updated_at=clock_timestamp()`, workspace, req.SourceID, reason); err != nil {
			return res, err
		}
	} else {
		// Links that exist now are revoked for good. The object is remembered
		// as revoked, and BuildLinksTx revokes links created later for any
		// release installed before this event, so links written after the
		// fact cannot bring the old content back.
		if _, err := tx.Exec(ctx, `UPDATE knowledge_source_links SET link_state='revoked', revoked_at=clock_timestamp(), revocation_id=$4
			WHERE workspace_id=$1 AND source_id=$2 AND location=$3 AND link_state='active'`, workspace, req.SourceID, req.Location, eventID); err != nil {
			return res, err
		}
		// A deletion stays a deletion, which the decision function treats as
		// withdrawn for sources that withdraw on delete. Anything else is a
		// revoked object.
		state := "revoked"
		if req.Kind == KindDeleted {
			state = "deleted"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO source_objects(workspace_id,source_id,location,state,updated_at) VALUES($1,$2,$3,$4,clock_timestamp())
			ON CONFLICT (workspace_id,source_id,location) DO UPDATE SET state=$4,updated_at=clock_timestamp()`, workspace, req.SourceID, req.Location, state); err != nil {
			return res, err
		}
	}

	res.LinksComplete = true
	if releaseID != "" {
		complete, err := HasManifestTx(ctx, tx, workspace, releaseID)
		if err != nil {
			return res, err
		}
		res.LinksComplete = complete
		if complete {
			if err := tx.QueryRow(ctx, `SELECT count(DISTINCT knowledge_uri) FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2 AND source_id=$3
				AND ($4='' OR location=$4)`, workspace, releaseID, req.SourceID, req.Location).Scan(&res.AffectedItems); err != nil {
				return res, err
			}
		}
		if complete {
			// knowledge lifecycle keeps the history of every withdrawal. The permission
			// decision stays here and in source_access_allowed: this only
			// records which items it took out of service, with the reason
			// code and never any text.
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_lifecycle_events(workspace_id,id,knowledge_uri,event_kind,from_state,to_state,reason_code,actor,release_id,source_id,dedupe_key)
				SELECT $1, gen_random_uuid(), u.knowledge_uri, 'source-withdrawn', 'served', 'withdrawn', $5, $6, $2::uuid, $3, 'source-withdrawn:'||$7||':'||u.knowledge_uri
				FROM (SELECT DISTINCT knowledge_uri FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2::uuid AND source_id=$3
				AND ($4='' OR location=$4)) u ON CONFLICT (workspace_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
				workspace, releaseID, req.SourceID, req.Location, req.Reason, req.Actor, eventID); err != nil {
				return res, err
			}
		}
	}

	if req.Purge {
		tag, err := tx.Exec(ctx, `UPDATE source_snapshots SET content='', purged_at=clock_timestamp(), purge_reason=$4
			WHERE workspace_id=$1 AND source_id=$2 AND ($3='' OR location=$3) AND content<>''`, workspace, req.SourceID, req.Location, purgeReason(req.Reason))
		if err != nil {
			return res, err
		}
		res.Purged = int(tag.RowsAffected())
		if _, err := tx.Exec(ctx, `UPDATE evidence_links SET verification_state='rejected' WHERE workspace_id=$1 AND snapshot_id IN
			(SELECT id FROM source_snapshots WHERE workspace_id=$1 AND source_id=$2 AND ($3='' OR location=$3)) AND verification_state<>'rejected'`,
			workspace, req.SourceID, req.Location); err != nil {
			return res, err
		}
	}

	needHold := releaseID != "" && !res.LinksComplete
	res.Held = needHold && !held
	res.RetrievalDisabled = needHold
	after := generation + 1
	if needHold {
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET publication_generation=$2, publication_hold=true,
			hold_reason_code=CASE WHEN publication_hold THEN hold_reason_code ELSE 'source-revoked' END,
			hold_actor=CASE WHEN publication_hold THEN hold_actor ELSE 'source-sync' END,
			held_at=coalesce(held_at, clock_timestamp()), retrieval_unavailable=true WHERE id=$1`, workspace, after); err != nil {
			return res, err
		}
		if !held {
			sum := sha256.Sum256([]byte("source-revoked:" + eventID))
			if _, err := tx.Exec(ctx, `INSERT INTO publication_control_events(workspace_id,id,kind,outcome,actor,reason_code,generation_before,generation_after,request_digest,
				git_sha,previous_release_id) VALUES($1,$2,'hold','applied','source-sync','source-revoked',$3,$4,$5,$6,NULLIF($7,'')::uuid)`,
				workspace, uuid.NewString(), generation, after, hex.EncodeToString(sum[:]), sha, releaseID); err != nil {
				return res, err
			}
		}
	} else if _, err := tx.Exec(ctx, `UPDATE workspaces SET publication_generation=$2 WHERE id=$1`, workspace, after); err != nil {
		return res, err
	}
	res.GenerationAfter, res.EventID = after, eventID
	var release any
	if releaseID != "" {
		release = releaseID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO revocation_events(workspace_id,id,source_id,location,kind,reason_code,actor,release_id,affected_items,links_complete,held,
		retrieval_disabled,purged_snapshots,generation_before,generation_after) VALUES($1,$2,$3,$4,$5,$6,$7,$8::uuid,$9,$10,$11,$12,$13,$14,$15)`,
		workspace, eventID, req.SourceID, req.Location, req.Kind, req.Reason, req.Actor, release, res.AffectedItems, res.LinksComplete, res.Held,
		res.RetrievalDisabled, res.Purged, generation, after); err != nil {
		return res, err
	}
	_, err := audit.Append(ctx, tx, workspace, audit.Event{Actor: req.Actor, Action: "source-revoked", ObjectType: "source", ObjectID: req.SourceID,
		RequestID: eventID, Details: map[string]any{"kind": req.Kind, "reason": req.Reason, "affected_items": res.AffectedItems, "links_complete": res.LinksComplete,
			"held": res.Held, "retrieval_disabled": res.RetrievalDisabled, "purged": res.Purged, "object_scoped": req.Location != "",
			"generation_before": generation, "generation_after": after}})
	return res, err
}

func purgeReason(reason string) string {
	if len(reason) > 48 {
		n := 48
		for n > 0 && !utf8.RuneStart(reason[n]) {
			n--
		}
		return reason[:n]
	}
	return reason
}

// Revoke is RevokeTx in its own transaction. It is the operator entry point.
func (s Store) Revoke(ctx context.Context, req RevokeRequest) (RevokeResult, error) {
	var res RevokeResult
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, err = RevokeTx(ctx, tx, s.Workspace, req)
		return err
	})
	return res, err
}

// RestoreRequest clears an operator's whole-source revocation.
type RestoreRequest struct {
	SourceID string
	Reason   string
	Actor    string
}

// Restore is the operator action that clears a whole-source operator
// revocation. It does not allow the source: it sets the access state to
// unknown, which still denies, so content is shared again only after the
// next sync's provider check (or attestation) succeeds. It does not lift a
// publication hold, re-serve purged bodies or un-revoke object links. A
// source denied automatically (by the provider, an expired attestation or
// withdrawn shareability) is not operator-held and returns
// ErrNotOperatorRevoked: the next successful check lifts it.
func (s Store) Restore(ctx context.Context, req RestoreRequest) error {
	if req.SourceID == "" || !reasonPattern.MatchString(req.Reason) || req.Actor == "" {
		return errors.New("invalid restore request")
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var state, reason string
		err := tx.QueryRow(ctx, `SELECT state, reason_code FROM source_access_state WHERE workspace_id=$1 AND source_id=$2 FOR UPDATE`,
			s.Workspace, req.SourceID).Scan(&state, &reason)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotOperatorRevoked
		case err != nil:
			return err
		case !operatorHeld(state, reason):
			return ErrNotOperatorRevoked
		}
		if _, err := tx.Exec(ctx, `UPDATE source_access_state SET state='unknown', reason_code='operator-restored', proof='none',
			checked_at=clock_timestamp(), expires_at=clock_timestamp(), version=version+1, updated_at=clock_timestamp()
			WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, req.SourceID); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: req.Actor, Action: "source-restored", ObjectType: "source", ObjectID: req.SourceID,
			Details: map[string]any{"reason": req.Reason, "previous_reason": reason}})
		return err
	})
	if err != nil {
		return fmt.Errorf("restore source: %w", err)
	}
	return nil
}
