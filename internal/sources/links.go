package sources

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// LinkResult reports what BuildLinksTx found. Complete means every resource
// every item cites resolved to a registered source, so the release has a
// manifest and a revocation can name exactly the items it affects.
type LinkResult struct {
	Items      int
	Links      int
	Unresolved int
	Complete   bool
}

// ManifestComplete and ManifestBackfilled are the manifest states.
const (
	ManifestComplete   = "complete"
	ManifestBackfilled = "backfilled"
)

// BuildLinksTx writes the reverse links of one release: for each item stored
// under itemSHA, one row per cited source object, keyed by release and URI.
// It writes the manifest only when every cited resource resolved, and is
// idempotent. itemSHA is the stored key of the items: a candidate key during
// publication, or the published SHA when backfilling an installed release.
func BuildLinksTx(ctx context.Context, tx pgx.Tx, workspace, releaseID, itemSHA, manifestState string) (LinkResult, error) {
	var res LinkResult
	conns, err := loadConnections(ctx, tx, workspace, false)
	if err != nil {
		return res, err
	}
	known := func(source, location string) bool {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_objects WHERE workspace_id=$1 AND source_id=$2 AND location=$3)`,
			workspace, source, location).Scan(&ok)
		return err == nil && ok
	}
	rows, err := tx.Query(ctx, `SELECT uri, coalesce(metadata->'sources','[]'::jsonb),
		coalesce(metadata->'data_access'->'source_ref'->>'connection_id',''), coalesce(metadata->'data_access'->'source_ref'->>'resource_id','')
		FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2 ORDER BY uri`,
		workspace, itemSHA)
	if err != nil {
		return res, err
	}
	type item struct {
		uri       string
		resources []string
		// A data-access contract also names a registered connection (KF-32).
		connection, resource string
	}
	var items []item
	for rows.Next() {
		var it item
		var raw []byte
		if err := rows.Scan(&it.uri, &raw, &it.connection, &it.resource); err != nil {
			rows.Close()
			return res, err
		}
		_ = json.Unmarshal(raw, &it.resources)
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	res.Items = len(items)
	for _, it := range items {
		seen := map[Ref]bool{}
		refs := make([]Ref, 0, len(it.resources)+1)
		for _, resource := range it.resources {
			ref, ok := Resolve(resource, conns, known)
			if !ok {
				res.Unresolved++
				continue
			}
			refs = append(refs, ref)
		}
		if it.connection != "" {
			if ref, ok := contractRef(conns, it.connection, it.resource); ok {
				refs = append(refs, ref)
			} else {
				res.Unresolved++
			}
		}
		for _, ref := range refs {
			key := Ref{SourceID: ref.SourceID, Location: ref.Location}
			if seen[key] {
				continue
			}
			seen[key] = true
			var snapshot *string
			var version, digest string
			var sid string
			err := tx.QueryRow(ctx, `SELECT id::text, revision, digest FROM source_snapshots WHERE workspace_id=$1 AND source_id=$2 AND location=$3
				AND ($4='' OR revision=$4) ORDER BY observed_at DESC LIMIT 1`, workspace, ref.SourceID, ref.Location, ref.Version).Scan(&sid, &version, &digest)
			switch {
			case err == nil:
				snapshot = &sid
			case errors.Is(err, pgx.ErrNoRows):
				version = ref.Version
			default:
				return res, err
			}
			// An object revoked after this release was installed stays revoked
			// for it, whenever its links are written.
			var revID *string
			var revAt *time.Time
			err = tx.QueryRow(ctx, `SELECT e.id::text, e.created_at FROM revocation_events e
				WHERE e.workspace_id=$1 AND e.source_id=$2 AND e.location=$3 AND e.created_at > (SELECT installed_at FROM knowledge_releases WHERE workspace_id=$1 AND id=$4::uuid)
				ORDER BY e.created_at DESC LIMIT 1`, workspace, ref.SourceID, ref.Location, releaseID).Scan(&revID, &revAt)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return res, err
			}
			state := "active"
			if revID != nil {
				state = "revoked"
			}
			tag, err := tx.Exec(ctx, `INSERT INTO knowledge_source_links(workspace_id,release_id,knowledge_uri,source_id,location,version,digest,snapshot_id,link_state,revoked_at,revocation_id)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8::uuid,$9,$10,$11::uuid) ON CONFLICT DO NOTHING`, workspace, releaseID, it.uri, ref.SourceID, ref.Location, version, digest, snapshot, state, revAt, revID)
			if err != nil {
				return res, err
			}
			res.Links += int(tag.RowsAffected())
		}
	}
	res.Complete = res.Unresolved == 0
	if res.Complete {
		if _, err := tx.Exec(ctx, `INSERT INTO release_source_manifests(workspace_id,release_id,state,items,links)
			VALUES($1,$2,$3,$4,(SELECT count(*) FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2)) ON CONFLICT DO NOTHING`,
			workspace, releaseID, manifestState, res.Items); err != nil {
			return res, err
		}
	}
	return res, nil
}

// HasManifestTx reports whether a release's links are complete.
func HasManifestTx(ctx context.Context, tx pgx.Tx, workspace, releaseID string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM release_source_manifests WHERE workspace_id=$1 AND release_id=$2)`, workspace, releaseID).Scan(&ok)
	return ok, err
}

// Link is one reverse link, as listed for operators and downstream specs.
type Link struct {
	ReleaseID    string
	KnowledgeURI string
	SourceID     string
	Location     string
	Version      string
	Digest       string
	State        string
}

// LinksFor lists the links of one item in one release.
func (s Store) LinksFor(ctx context.Context, releaseID, knowledgeURI string) ([]Link, error) {
	var out []Link
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT release_id::text, knowledge_uri, source_id, location, version, digest, link_state
			FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2 AND ($3='' OR knowledge_uri=$3) ORDER BY knowledge_uri, source_id, location`,
			s.Workspace, releaseID, knowledgeURI)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l Link
			if err := rows.Scan(&l.ReleaseID, &l.KnowledgeURI, &l.SourceID, &l.Location, &l.Version, &l.Digest, &l.State); err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	return out, err
}

// ItemsFromSource lists the knowledge URIs of one release that cite a source
// (and optionally one location). The result is what a revocation affects.
func (s Store) ItemsFromSource(ctx context.Context, releaseID, sourceID, location string) ([]string, error) {
	var out []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT knowledge_uri FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2 AND source_id=$3
			AND ($4='' OR location=$4) ORDER BY knowledge_uri`, s.Workspace, releaseID, sourceID, location)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var uri string
			if err := rows.Scan(&uri); err != nil {
				return err
			}
			out = append(out, uri)
		}
		return rows.Err()
	})
	return out, err
}

// contractRef maps a data-access contract's source_ref to a link on the
// registered connection. The connection may be named by its source id or its
// stable connection id.
func contractRef(conns []Connection, connection, resource string) (Ref, bool) {
	for _, c := range conns {
		if c.Retired || (c.SourceID != connection && c.ID != connection) {
			continue
		}
		return Ref{SourceID: c.SourceID, Location: ContractLocation(resource)}, true
	}
	return Ref{}, false
}
