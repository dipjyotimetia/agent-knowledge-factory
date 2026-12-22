package governance

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MaxScanItems bounds the items one scan reads. A larger release is scanned in
// part and reported as truncated: the scan never loads without bound.
const MaxScanItems = 5000

// ScanResult reports one Scan. It carries counts and identifiers, no text.
type ScanResult struct {
	ReleaseID string         `json:"release_id"`
	Items     int            `json:"items"`
	Truncated bool           `json:"truncated"`
	Claims    int            `json:"claims"`
	Stats     claims.Stats   `json:"stats"`
	Summary   claims.Summary `json:"summary"`
	// Opened counts conflicts seen for the first time or reopened.
	Opened int `json:"opened"`
	// Seen is the number of conflicts present in this release.
	Seen     int `json:"seen"`
	Resolved int `json:"resolved"`
	Tasks    int `json:"tasks"`
}

type scanItem struct {
	uri, path, itemType string
	owner               string
	item                claims.Item
}

// Scan extracts the claims of the items the active release serves and records
// the conflicts between them. It is deterministic and idempotent: a repeated or
// concurrent scan of one release writes the same claims and the same conflicts,
// each conflict once. The scan reads only items that are currently served
// (index.ServedItems, the predicate every read path uses), so guidance that is
// withdrawn, expired, outside its data-access window or cites a revoked source
// makes no claim.
func (s Store) Scan(ctx context.Context) (ScanResult, error) {
	var res ScanResult
	var releaseID, sha string
	var items []scanItem
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,''), published_sha FROM workspaces WHERE id=$1`, s.Workspace).Scan(&releaseID, &sha); err != nil {
			return err
		}
		if releaseID == "" {
			return ErrNoRelease
		}
		links, err := loadLinks(ctx, tx, s.Workspace, releaseID)
		if err != nil {
			return err
		}
		served, err := index.ServedItems(ctx, tx, s.Workspace, releaseID, now, s.limit()+1)
		if err != nil {
			return err
		}
		for _, it := range served {
			if len(items) >= s.limit() {
				res.Truncated = true
				break
			}
			item, err := buildItem(it.URI, it.Path, it.ItemType, it.Body, it.Metadata, it.Digest, links[it.URI])
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		return nil
	})
	if err != nil {
		return res, wrapErr("governance scan load", err)
	}
	res.ReleaseID, res.Items = releaseID, len(items)
	if s.AfterLoad != nil {
		s.AfterLoad()
	}
	var all []claims.KnowledgeClaim
	owners := map[string]string{}
	for _, it := range items {
		owners[it.uri] = it.owner
		got, st := claims.Extract(it.item, s.Policy)
		all = append(all, got...)
		res.Stats.Unscoped += st.Unscoped
		res.Stats.RejectedSecret += st.RejectedSecret
		if s.Proposer != nil {
			model, ms := claims.ExtractModel(ctx, it.item, s.Policy, s.Proposer)
			all = append(all, model...)
			res.Stats.RejectedModel += ms.RejectedModel
		}
	}
	res.Claims = len(all)
	conflicts, summary := claims.Detect(all)
	if s.Vectorizer != nil {
		extra := claims.Similar(ctx, all, s.Vectorizer, s.SimilarMin)
		conflicts = append(conflicts, extra...)
		summary.Conflicts += len(extra)
		slices.SortFunc(conflicts, func(a, b claims.Conflict) int { return cmp.Compare(a.Signature, b.Signature) })
	}
	res.Summary = summary
	version := s.Policy.Version()
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		res.Opened, res.Seen, res.Resolved, res.Tasks = 0, 0, 0, 0
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "governance-scan:"+s.Workspace); err != nil {
			return err
		}
		var current string
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,'') FROM workspaces WHERE id=$1 FOR SHARE`, s.Workspace).Scan(&current); err != nil {
			return err
		}
		if current != releaseID {
			return ErrStale
		}
		if err := insertClaims(ctx, tx, s.Workspace, releaseID, version, all); err != nil {
			return err
		}
		signatures := make([]string, 0, len(conflicts))
		for _, c := range conflicts {
			signatures = append(signatures, c.Signature)
			res.Seen++
			opened, tasks, err := s.upsertConflict(ctx, tx, releaseID, version, c, owners)
			if err != nil {
				return err
			}
			if opened {
				res.Opened++
			}
			res.Tasks += tasks
		}
		slices.Sort(signatures)
		// A truncated scan did not read every served item, so a conflict whose
		// items were not all read may still be present. Only conflicts whose
		// items were all read can be resolved as no longer present.
		var scope []string
		if res.Truncated {
			scope = make([]string, 0, len(items))
			for _, it := range items {
				scope = append(scope, it.uri)
			}
		}
		resolved, err := s.resolveVanished(ctx, tx, releaseID, version, signatures, scope)
		if err != nil {
			return err
		}
		res.Resolved = resolved
		if s.BeforeCommit != nil {
			return s.BeforeCommit()
		}
		return nil
	})
	return res, wrapErr("governance scan record", err)
}

func (s Store) upsertConflict(ctx context.Context, tx pgx.Tx, releaseID, version string, c claims.Conflict, owners map[string]string) (opened bool, tasks int, err error) {
	var ownerSet []string
	seen := map[string]bool{}
	for _, uri := range c.URIs {
		if o := owners[uri]; o != "" && !seen[o] {
			seen[o] = true
			ownerSet = append(ownerSet, o)
		}
	}
	slices.Sort(ownerSet)
	if c.Targets == nil {
		c.Targets = []string{}
	}
	if ownerSet == nil {
		ownerSet = []string{}
	}
	var preferred any
	if c.PreferredClaimID != "" {
		preferred = c.PreferredClaimID
	}
	ids := make([]uuid.UUID, len(c.ClaimIDs))
	for i, id := range c.ClaimIDs {
		ids[i] = uuid.MustParse(id)
	}
	var id string
	var inserted bool
	var reopened int
	err = tx.QueryRow(ctx, `INSERT INTO claim_conflicts(workspace_id,id,signature,identity_key,domain,entity,predicate,scope,status,resolution,reason_code,claim_ids,knowledge_uris,
		preferred_claim_id,target_uris,owners,policy_version,first_release_id,last_release_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,'open',$9,$10,$11,$12,$13,$14,$15,$16,$17,$17)
		ON CONFLICT (workspace_id, signature) DO UPDATE SET last_seen_at=now(), last_release_id=EXCLUDED.last_release_id, policy_version=EXCLUDED.policy_version,
		  resolution=EXCLUDED.resolution, reason_code=EXCLUDED.reason_code, preferred_claim_id=EXCLUDED.preferred_claim_id,
		  target_uris=EXCLUDED.target_uris, owners=EXCLUDED.owners,
		  reopened=claim_conflicts.reopened + CASE WHEN claim_conflicts.status='resolved' THEN 1 ELSE 0 END,
		  resolved_at=CASE WHEN claim_conflicts.status='resolved' THEN NULL ELSE claim_conflicts.resolved_at END,
		  resolved_by=CASE WHEN claim_conflicts.status='resolved' THEN NULL ELSE claim_conflicts.resolved_by END,
		  resolved_reason=CASE WHEN claim_conflicts.status='resolved' THEN NULL ELSE claim_conflicts.resolved_reason END,
		  resolved_release_id=CASE WHEN claim_conflicts.status='resolved' THEN NULL ELSE claim_conflicts.resolved_release_id END,
		  status=CASE WHEN claim_conflicts.status='resolved' THEN 'open' ELSE claim_conflicts.status END
		RETURNING id::text, (xmax = 0), reopened`,
		s.Workspace, uuid.NewString(), c.Signature, c.IdentityKey, c.Domain, c.Entity, c.Predicate, c.Scope, c.Resolution, c.Reason, ids, c.URIs, preferred,
		c.Targets, ownerSet, version, releaseID).Scan(&id, &inserted, &reopened)
	if err != nil {
		return false, 0, err
	}
	dedupe := fmt.Sprintf("conflict-opened:%s:%d", c.Signature, reopened)
	wrote, err := recordEvent(ctx, tx, s.Workspace, version, Event{URI: c.URIs[0], Kind: "conflict-opened", To: "open", Reason: c.Reason, Actor: ActorScan, ReleaseID: releaseID, Dedupe: dedupe})
	if err != nil {
		return false, 0, err
	}
	if wrote {
		opened = true
		if _, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: ActorScan, Action: "knowledge-conflict-opened", ObjectType: "claim_conflict", ObjectID: id,
			Details: map[string]any{"resolution": c.Resolution, "reason": c.Reason, "uris": len(c.URIs), "policy_version": version}}); err != nil {
			return false, 0, err
		}
	}
	if c.Resolution == claims.ResolutionEscalated {
		owner := ""
		if len(ownerSet) > 0 {
			owner = ownerSet[0]
		}
		tag, err := tx.Exec(ctx, `INSERT INTO review_tasks(workspace_id,id,knowledge_uri,kind,state,due_at,owner,release_id,conflict_id,dedupe_key)
			VALUES($1,$2,$3,'conflict','open',$4,$5,$6,$7,$8) ON CONFLICT (workspace_id, dedupe_key) DO NOTHING`,
			s.Workspace, uuid.NewString(), c.URIs[0], s.now(), owner, releaseID, id, "conflict:"+c.Signature)
		if err != nil {
			return false, 0, err
		}
		tasks = int(tag.RowsAffected())
	}
	return opened, tasks, nil
}

// resolveVanished resolves open conflicts whose signature is not in present.
// A nil scope means every served item was read. Otherwise only conflicts whose
// items are all in scope are considered: the rest were not read and may still
// be present.
func (s Store) resolveVanished(ctx context.Context, tx pgx.Tx, releaseID, version string, present, scope []string) (int, error) {
	rows, err := tx.Query(ctx, `UPDATE claim_conflicts SET status='resolved', resolved_at=now(), resolved_by=$4, resolved_reason='no-longer-present', resolved_release_id=$2::uuid
		WHERE workspace_id=$1 AND status IN ('open','acknowledged') AND NOT (signature = ANY($3::text[]))
		AND ($5::text[] IS NULL OR knowledge_uris <@ $5::text[]) RETURNING id::text, signature, knowledge_uris[1]`,
		s.Workspace, releaseID, present, ActorScan, scope)
	if err != nil {
		return 0, err
	}
	type gone struct{ id, signature, uri string }
	var list []gone
	for rows.Next() {
		var g gone
		if err := rows.Scan(&g.id, &g.signature, &g.uri); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, g := range list {
		if _, err := recordEvent(ctx, tx, s.Workspace, version, Event{URI: g.uri, Kind: "conflict-resolved", From: "open", To: "resolved", Reason: "no-longer-present",
			Actor: ActorScan, ReleaseID: releaseID, Dedupe: "conflict-resolved:" + g.signature + ":" + releaseID}); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE review_tasks SET state='closed', closed_at=now(), close_reason='conflict-resolved', updated_at=now()
			WHERE workspace_id=$1 AND conflict_id=$2::uuid AND state<>'closed'`, s.Workspace, g.id); err != nil {
			return 0, err
		}
		if _, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: ActorScan, Action: "knowledge-conflict-resolved", ObjectType: "claim_conflict", ObjectID: g.id,
			Details: map[string]any{"reason": "no-longer-present", "policy_version": version}}); err != nil {
			return 0, err
		}
	}
	return len(list), nil
}

func loadLinks(ctx context.Context, tx pgx.Tx, workspace, releaseID string) (map[string][]claims.SourceRef, error) {
	rows, err := tx.Query(ctx, `SELECT l.knowledge_uri, l.source_id, coalesce(s.classification, c.default_classification), l.digest
		FROM knowledge_source_links l
		JOIN source_connections c ON (c.workspace_id, c.source_id) = (l.workspace_id, l.source_id)
		LEFT JOIN source_snapshots s ON (s.workspace_id, s.id) = (l.workspace_id, l.snapshot_id)
		WHERE l.workspace_id=$1 AND l.release_id=$2::uuid AND l.link_state='active' ORDER BY l.knowledge_uri, l.source_id, l.location`, workspace, releaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]claims.SourceRef{}
	for rows.Next() {
		var uri string
		var ref claims.SourceRef
		if err := rows.Scan(&uri, &ref.ID, &ref.Classification, &ref.Digest); err != nil {
			return nil, err
		}
		out[uri] = append(out[uri], ref)
	}
	return out, rows.Err()
}

// buildItem turns a served item into scan input. Metadata that is not a JSON
// object fails the scan: guessing its scope or validity could hide a conflict.
func buildItem(uri, path, itemType, body string, raw []byte, digest string, links []claims.SourceRef) (scanItem, error) {
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(raw, &meta); err != nil {
		return scanItem{}, fmt.Errorf("governance scan: item metadata %s: %w", uri, err)
	}
	it := claims.Item{URI: uri, Path: path, ItemType: itemType, Body: body, Sources: links, ContentDigest: digest, Meta: lifecycle.Metadata{URI: uri, Scope: lifecycle.ScopeWorkspace}}
	owner := ""
	if block, ok := meta["lifecycle"]; ok {
		var st lifecycle.Stored
		if json.Unmarshal(block, &st) == nil {
			it.Meta = st.Metadata()
			it.Meta.URI = uri
			owner = st.Owner
		}
	}
	if da, ok := meta["data_access"]; ok {
		var anyView any
		if json.Unmarshal(da, &anyView) == nil {
			if view := dataaccess.ViewFromMetadata(anyView); view != nil {
				c := view.Contract
				it.Contract = &c
			}
		}
	}
	return scanItem{uri: uri, path: path, itemType: itemType, owner: owner, item: it}, nil
}

// insertClaims writes the release's claims in one batch, so the advisory lock
// is held for one round trip instead of one per claim.
func insertClaims(ctx context.Context, tx pgx.Tx, workspace, releaseID, version string, all []claims.KnowledgeClaim) error {
	if len(all) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, c := range all {
		// A contract claim quotes no text. A nil slice would be written as
		// NULL, which the column refuses, and fail the whole scan.
		spans := c.SpanIDs
		if spans == nil {
			spans = []string{}
		}
		batch.Queue(`INSERT INTO knowledge_claims(workspace_id,release_id,id,knowledge_uri,identity_key,domain,entity,predicate,normalized_value,scope,valid_from,valid_until,
			source_span_ids,origin,authority_rank,authority_rule,authority_source,snapshot_digest,content_digest,policy_version)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20) ON CONFLICT DO NOTHING`,
			workspace, releaseID, c.ID, c.URI, c.IdentityKey(), c.Domain, c.Entity, c.Predicate, c.Value, c.Scope, c.ValidFrom, c.ValidUntil,
			spans, c.Origin, c.AuthorityRank, c.Rule, c.Source, c.SnapshotDigest, c.ContentDigest, version)
	}
	results := tx.SendBatch(ctx, batch)
	for range all {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	return results.Close()
}
