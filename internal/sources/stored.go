package sources

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
	"github.com/jackc/pgx/v5"
)

// Classify is the authority the operator's configuration gives one object of
// a source: contract, policy or secondary. Nothing a connector or a document
// says about itself takes part in it. A GitHub source classifies by path
// prefix; every other provider has one class for the whole source, under the
// "" key.
func Classify(src config.Source, location string) string {
	if providerName(src.Provider) != ProviderGitHub {
		return defaultClass(src)
	}
	path, ok := githubPath(location)
	if !ok {
		return "secondary"
	}
	if class := github.ClassifyPath(src.Classification, path); class == "contract" || class == "policy" {
		return class
	}
	return "secondary"
}

// StoredEvidence is one stored version of one source object, read for the
// release gate or an investigation. Content is empty when retention or a
// revocation emptied it: the version is still known by its digest, so it
// proves a citation, but it cannot support new text.
type StoredEvidence struct {
	SourceID, Location, Revision, Digest, Classification, Content string
	// Superseded is set when the source has a newer version of the object, or
	// the object was deleted. A superseded version supports only text that
	// cites exactly that version.
	Superseded bool
}

// StoredVersion names one version of one object, as a proposal recorded it.
type StoredVersion struct{ Location, Revision string }

// storedColumns selects a StoredEvidence from source_snapshots p joined to
// source_objects o. An object the sync has not recorded yet has no o, and its
// newest stored version counts as current.
const storedColumns = `p.source_id, p.location, p.revision, p.digest, p.classification, p.content,
	CASE WHEN o.source_id IS NOT NULL THEN o.state<>'active' OR o.snapshot_id IS DISTINCT FROM p.id
		ELSE EXISTS (SELECT 1 FROM source_snapshots n WHERE n.workspace_id=p.workspace_id AND n.source_id=p.source_id
			AND n.location=p.location AND n.observed_at > p.observed_at) END
	FROM source_snapshots p LEFT JOIN source_objects o
		ON (o.workspace_id,o.source_id,o.location)=(p.workspace_id,p.source_id,p.location)`

func scanStored(rows pgx.Rows, into *[]StoredEvidence) error {
	defer rows.Close()
	for rows.Next() {
		var e StoredEvidence
		if err := rows.Scan(&e.SourceID, &e.Location, &e.Revision, &e.Digest, &e.Classification, &e.Content, &e.Superseded); err != nil {
			return err
		}
		*into = append(*into, e)
	}
	return rows.Err()
}

// CitedEvidence returns the stored versions behind a release candidate: for
// every cited resource, the exact version it names or, when it names none,
// the current one; every version in proposed; and the current objects of the
// pinned sources, which an operator listed one by one. A resource or version
// that is not stored, not registered, or not shareable now is left out, so
// the caller sees no evidence for it. It never contacts a provider: what a
// release may cite does not depend on the pin configured today or on a
// provider being reachable.
func (s Store) CitedEvidence(ctx context.Context, resources []string, proposed []StoredVersion) ([]StoredEvidence, error) {
	var found []StoredEvidence
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		found = nil
		conns, err := loadConnections(ctx, tx, s.Workspace, false)
		if err != nil {
			return err
		}
		known := objectKnown(ctx, tx, s.Workspace)
		asked := map[Ref]bool{}
		// Two sources may cover the same object. The one the resource
		// resolves to is preferred; the other is read only when that one
		// has not stored the version.
		read := func(ref Ref) error {
			if asked[ref] {
				return nil
			}
			asked[ref] = true
			rows, err := tx.Query(ctx, `SELECT `+storedColumns+`
				WHERE p.workspace_id=$1 AND p.location=$3 AND p.identity_state='proven' AND ($4='' OR p.revision=$4)
					AND source_access_allowed(p.workspace_id,p.source_id,p.location)
				ORDER BY p.source_id=$2 DESC, o.snapshot_id IS NOT DISTINCT FROM p.id DESC, p.observed_at DESC LIMIT 1`,
				s.Workspace, ref.SourceID, ref.Location, ref.Version)
			if err != nil {
				return err
			}
			return scanStored(rows, &found)
		}
		for _, resource := range resources {
			ref, ok, err := Resolve(resource, conns, known)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if err := read(ref); err != nil {
				return err
			}
		}
		for _, v := range proposed {
			if v.Revision == "" {
				continue
			}
			if err := read(Ref{Location: v.Location, Version: v.Revision}); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT `+storedColumns+`
			JOIN source_connections c ON (c.workspace_id,c.source_id)=(p.workspace_id,p.source_id)
			WHERE p.workspace_id=$1 AND c.mode='pinned' AND c.retired_at IS NULL AND o.state='active' AND o.snapshot_id=p.id
				AND p.classification IN ('contract','policy') AND source_access_allowed(p.workspace_id,p.source_id,p.location)
			ORDER BY p.source_id, p.location`, s.Workspace)
		if err != nil {
			return err
		}
		return scanStored(rows, &found)
	})
	if err != nil {
		return nil, fmt.Errorf("read cited evidence: %w", err)
	}
	type version struct{ source, location, revision string }
	seen := map[version]bool{}
	out := found[:0]
	for _, e := range found {
		key := version{e.SourceID, e.Location, e.Revision}
		if !seen[key] {
			seen[key] = true
			out = append(out, e)
		}
	}
	return out, nil
}

// Bounds of the tracked documents one investigation reads.
const (
	maxGapDocuments = 10
	maxGapBytes     = 512 << 10
)

// GapEvidence returns the current stored documents of the tracked sources
// that a gap is about: first those cited by the pages the gap names, in the
// release the attempt is based on, then those whose text matches the gap,
// contract and policy before secondary. Pinned sources are left out, because
// an investigation fetches those. Only what is shareable now is returned, at
// most limit documents and never more than the fixed bounds above. Nothing is
// fetched: a tracked document is as current as its last sync.
//
// The match ranks every current document of the workspace. An index would not
// help: the query is one word or another, and row-level security keeps the
// text operator from using one.
func (s Store) GapEvidence(ctx context.Context, gapID, releaseID string, limit int) ([]StoredEvidence, error) {
	limit = min(limit, maxGapDocuments)
	if limit <= 0 {
		return nil, nil
	}
	var found []StoredEvidence
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		found = nil
		// The gap's own words are quoted lexemes joined by OR, so nothing in
		// them is read as query syntax.
		rows, err := tx.Query(ctx, `WITH gap AS (
				SELECT knowledge_refs, (SELECT coalesce(string_agg(quote_literal(lexeme), ' | '), '')::tsquery
					FROM unnest(to_tsvector('english'::regconfig, left(concat_ws(' ', summary, observed, expected), 20000)))) AS words
				FROM gap_reports WHERE workspace_id=$1 AND id=$2::uuid),
			picked AS (
				SELECT p.id, EXISTS (SELECT 1 FROM knowledge_source_links l WHERE l.workspace_id=p.workspace_id AND l.release_id=$3::uuid
						AND l.source_id=p.source_id AND l.location=p.location AND l.knowledge_uri=ANY(gap.knowledge_refs)) AS cited,
					ts_rank_cd(p.search, gap.words, 1) AS rank
				FROM gap, source_snapshots p
				JOIN source_objects o ON (o.workspace_id,o.source_id,o.location)=(p.workspace_id,p.source_id,p.location) AND o.snapshot_id=p.id
				JOIN source_connections c ON (c.workspace_id,c.source_id)=(p.workspace_id,p.source_id)
				WHERE p.workspace_id=$1 AND c.mode='tracked' AND c.retired_at IS NULL AND o.state='active'
					AND p.identity_state='proven' AND p.content<>'' AND octet_length(p.content)<=$5)
			SELECT `+storedColumns+` JOIN picked k ON k.id=p.id
			WHERE p.workspace_id=$1 AND (k.cited OR k.rank>0) AND source_access_allowed(p.workspace_id,p.source_id,p.location)
			ORDER BY k.cited DESC, p.classification IN ('contract','policy') DESC, k.rank DESC, p.source_id, p.location LIMIT $4`,
			s.Workspace, gapID, releaseID, limit, maxGapBytes)
		if err != nil {
			return err
		}
		return scanStored(rows, &found)
	})
	if err != nil {
		return nil, fmt.Errorf("read gap evidence: %w", err)
	}
	out, size := found[:0], 0
	for _, e := range found {
		if size+len(e.Content) > maxGapBytes {
			continue
		}
		size += len(e.Content)
		out = append(out, e)
	}
	return out, nil
}

// reclassifyTx applies the operator's current classification to every stored
// version of a source, so raising or lowering a source's authority takes
// effect at once and for old versions too, instead of when each object next
// changes.
func reclassifyTx(ctx context.Context, tx pgx.Tx, workspace string, src config.Source) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT location, classification FROM source_snapshots WHERE workspace_id=$1 AND source_id=$2`, workspace, src.ID)
	if err != nil {
		return err
	}
	changed := map[string][]string{}
	var location, class string
	if _, err := pgx.ForEachRow(rows, []any{&location, &class}, func() error {
		if want := Classify(src, location); want != class {
			changed[want] = append(changed[want], location)
		}
		return nil
	}); err != nil {
		return err
	}
	var errs []error
	for class, locations := range changed {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET classification=$3 WHERE workspace_id=$1 AND source_id=$2
			AND location=ANY($4) AND classification<>$3`, workspace, src.ID, class, locations)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
