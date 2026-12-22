package governance

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// WithdrawRequest withdraws one knowledge item. Actor is the configured
// operator identity, never a request field of a client.
type WithdrawRequest struct {
	URI    string
	Reason string
	Actor  string
}

// WithdrawResult holds no text.
type WithdrawResult struct {
	ID              string `json:"id"`
	NoChange        bool   `json:"no_change"`
	InActiveRelease bool   `json:"in_active_release"`
	GenerationAfter int64  `json:"generation_after"`
}

// Withdraw denies a URI in every read, release and historical revision until a
// remediation release lifts it. It needs the operator database role: the
// insert is guarded by a trigger as well. It advances the publication
// generation under the workspace lock that promotion also takes, so a staged
// promotion that was validated before the withdrawal fails its generation
// check. It writes nothing to Git.
func (s Store) Withdraw(ctx context.Context, req WithdrawRequest) (WithdrawResult, error) {
	var res WithdrawResult
	if !ValidURI(req.URI) || !reasonRE.MatchString(req.Reason) || !actorRE.MatchString(req.Actor) {
		return res, ErrInvalid
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var operator bool
		if err := tx.QueryRow(ctx, `SELECT akf_is_operator()`).Scan(&operator); err != nil {
			return err
		}
		if !operator {
			return ErrOperatorRequired
		}
		var generation int64
		var releaseID, sha string
		if err := tx.QueryRow(ctx, `SELECT publication_generation, coalesce(active_release_id::text,''), published_sha FROM workspaces WHERE id=$1 FOR UPDATE`,
			s.Workspace).Scan(&generation, &releaseID, &sha); err != nil {
			return err
		}
		var existing string
		err := tx.QueryRow(ctx, `SELECT id::text FROM knowledge_withdrawals WHERE workspace_id=$1 AND knowledge_uri=$2 AND active`, s.Workspace, req.URI).Scan(&existing)
		if err == nil {
			res.ID, res.NoChange, res.GenerationAfter = existing, true, generation
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The digest of the text being withdrawn. The active release's copy
		// first, else the newest stored copy, so an item that has already left
		// the active release can still be withdrawn from historical reads.
		var digest string
		err = tx.QueryRow(ctx, `SELECT knowledge_content_digest(title,description,body), git_sha = $3 FROM knowledge_items
			WHERE workspace_id=$1 AND uri=$2 AND git_sha NOT LIKE 'candidate:%' ORDER BY (git_sha=$3) DESC, created_at DESC LIMIT 1`,
			s.Workspace, req.URI, sha).Scan(&digest, &res.InActiveRelease)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownItem
		}
		if err != nil {
			return err
		}
		after := generation + 1
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET publication_generation=$2 WHERE id=$1`, s.Workspace, after); err != nil {
			return err
		}
		res.ID, res.GenerationAfter = uuid.NewString(), after
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,release_id,content_digest,withdrawn_by,generation_after)
			VALUES($1,$2,$3,$4,NULLIF($5,'')::uuid,$6,$7,$8)`, s.Workspace, res.ID, req.URI, req.Reason, releaseID, digest, req.Actor, after); err != nil {
			return err
		}
		if _, err := recordEvent(ctx, tx, s.Workspace, s.Policy.Version(), Event{URI: req.URI, Kind: "withdrawn", From: "served", To: "withdrawn", Reason: req.Reason,
			Actor: req.Actor, ReleaseID: releaseID, Generation: after}); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: req.Actor, Action: "knowledge-withdrawn", ObjectType: "knowledge_item", ObjectID: req.URI, RequestID: res.ID,
			Details: map[string]any{"reason": req.Reason, "in_active_release": res.InActiveRelease, "generation_before": generation, "generation_after": after}})
		return err
	})
	return res, wrapErr("withdraw knowledge", err)
}

// LiftTx lifts every active withdrawal that the release stored under itemKey
// remediates. It runs in the promotion transaction, after the receipts and the
// source check, and nowhere else: there is no command that clears a
// withdrawal. A withdrawal is lifted only when the release carries the URI with
// text that differs from the withdrawn text, the withdrawal was not recorded
// against unidentifiable text, and the source that caused it (if any) may be
// shared now. A URI the release no longer carries stays withdrawn, so adding it
// back unchanged is denied too. A lifted withdrawal still denies the withdrawn
// text itself (knowledge_withdrawn, WithdrawnInTx). It returns the lifted URIs.
func LiftTx(ctx context.Context, tx pgx.Tx, workspace, releaseID, itemKey, policyVersion string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT w.id::text, w.knowledge_uri FROM knowledge_withdrawals w
		JOIN knowledge_items ki ON (ki.workspace_id, ki.uri) = (w.workspace_id, w.knowledge_uri) AND ki.git_sha=$2
		WHERE w.workspace_id=$1 AND w.active AND w.content_digest <> ''
		  AND knowledge_content_digest(ki.title, ki.description, ki.body) <> w.content_digest
		  AND (w.source_id IS NULL OR source_access_allowed(w.workspace_id, w.source_id, ''))
		ORDER BY w.knowledge_uri`, workspace, itemKey)
	if err != nil {
		return nil, fmt.Errorf("lift withdrawals: %w", err)
	}
	type lift struct{ id, uri string }
	var list []lift
	for rows.Next() {
		var l lift
		if err := rows.Scan(&l.id, &l.uri); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lift withdrawals: %w", err)
		}
		list = append(list, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lift withdrawals: %w", err)
	}
	var out []string
	for _, l := range list {
		if _, err := tx.Exec(ctx, `UPDATE knowledge_withdrawals SET active=false, lifted_at=now(), lifted_release_id=$3::uuid, lift_reason='remediation-release'
			WHERE workspace_id=$1 AND id=$2::uuid AND active`, workspace, l.id, releaseID); err != nil {
			return nil, fmt.Errorf("lift withdrawals: %w", err)
		}
		if _, err := recordEvent(ctx, tx, workspace, policyVersion, Event{URI: l.uri, Kind: "reinstated", From: "withdrawn", To: "served", Reason: "remediation-release",
			Actor: ActorPromotion, ReleaseID: releaseID, Dedupe: "reinstated:" + l.id}); err != nil {
			return nil, fmt.Errorf("lift withdrawals: %w", err)
		}
		if _, err := audit.Append(ctx, tx, workspace, audit.Event{Actor: ActorPromotion, Action: "knowledge-reinstated", ObjectType: "knowledge_item", ObjectID: l.uri,
			Details: map[string]any{"release_id": releaseID, "reason": "remediation-release"}}); err != nil {
			return nil, fmt.Errorf("lift withdrawals: %w", err)
		}
		out = append(out, l.uri)
	}
	return out, nil
}

// WithdrawnInTx lists the withdrawn URIs that the tree stored under itemKey
// carries: every URI with an active withdrawal, and every URI, whatever its
// path, whose text is the text a withdrawal (active or lifted) was raised
// against. Rollback refuses a target that carries any, so a lift, a rename or a
// new URI prefix never makes a release with the withdrawn text a valid target.
func WithdrawnInTx(ctx context.Context, tx pgx.Tx, workspace, itemKey string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ki.uri FROM knowledge_items ki
		JOIN knowledge_withdrawals w ON w.workspace_id = ki.workspace_id
		WHERE ki.workspace_id=$1 AND ki.git_sha=$2 AND ((w.knowledge_uri = ki.uri AND w.active)
		  OR (w.content_digest <> '' AND w.content_digest = knowledge_content_digest(ki.title, ki.description, ki.body)))
		ORDER BY 1`, workspace, itemKey)
	if err != nil {
		return nil, fmt.Errorf("read withdrawn items: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, fmt.Errorf("read withdrawn items: %w", err)
		}
		out = append(out, uri)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read withdrawn items: %w", err)
	}
	return out, nil
}
