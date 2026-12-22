package publication

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/jackc/pgx/v5"
)

// quarantineRecord is one open quarantine as the gate sees it.
type quarantineRecord struct {
	id, sha string
	// digests maps path to the SHA-256 of the invalid content. It is nil when
	// the changed content could not be identified.
	digests map[string]string
}

func (s *Service) openQuarantines(ctx context.Context) ([]quarantineRecord, error) {
	var out []quarantineRecord
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text,git_sha,invalid_digests FROM release_quarantines
            WHERE workspace_id=$1 AND cleared_at IS NULL ORDER BY opened_at,id`, s.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var q quarantineRecord
			var raw []byte
			if err := rows.Scan(&q.id, &q.sha, &raw); err != nil {
				return err
			}
			if raw != nil {
				q.digests = map[string]string{}
				if err := json.Unmarshal(raw, &q.digests); err != nil {
					return err
				}
			}
			out = append(out, q)
		}
		return rows.Err()
	})
	return out, err
}

// quarantineGate denies a tree that is, or still contains, quarantined content.
// A descendant is not denied because of Git ancestry alone. It is denied while
// it carries the invalid change, and evaluated normally once that change is
// gone. trees are the Git tree and the tree that would be served; the content
// is denied in either. When the invalid content could not be identified, every descendant
// stays denied until an operator clears the quarantine.
func (s *Service) quarantineGate(ctx context.Context, op operation, sha string, trees ...map[string]string) (string, error) {
	open, err := s.openQuarantines(ctx)
	if err != nil {
		return "", err
	}
	open = append(open, op.pending...)
	var carried map[string]bool
	for _, q := range open {
		if q.sha == op.clearing {
			continue
		}
		if sha != "" && sha == q.sha {
			return "quarantined-release", nil
		}
		if q.digests != nil {
			if carried == nil {
				carried = map[string]bool{}
				for _, files := range trees {
					maps.Copy(carried, treeDigests(files))
				}
			}
			// The invalid content is denied at any path: moving or copying
			// it unchanged does not make it valid.
			for _, digest := range q.digests {
				if carried[digest] {
					return "quarantined-change", nil
				}
			}
			continue
		}
		if sha == "" {
			continue
		}
		descendant, err := s.Forge.IsAncestor(ctx, q.sha, sha)
		if err != nil {
			return "", err
		}
		if descendant {
			return "quarantined-descendant", nil
		}
	}
	return "", nil
}

// withheldFromClearing refuses to clear a quarantine whose own content the
// release would leave out. The gates below it read the served tree, so without
// this check they would pass a tree that does not contain what is being
// cleared.
func (s *Service) withheldFromClearing(ctx context.Context, sha string, withheld []Withheld) (string, error) {
	if len(withheld) == 0 {
		return "", nil
	}
	open, err := s.openQuarantines(ctx)
	if err != nil {
		return "", err
	}
	for _, q := range open {
		if q.sha != sha {
			continue
		}
		for _, w := range withheld {
			if q.digests == nil || containsDigest(q.digests, w.Digest) {
				return w.Reason, nil
			}
		}
	}
	return "", nil
}

func containsDigest(digests map[string]string, digest string) bool {
	for _, d := range digests {
		if d == digest {
			return true
		}
	}
	return false
}

// quarantineDigests identifies the content a commit introduced relative to a
// reference tree. ok is false when either tree is unavailable, so callers
// record the quarantine as unresolved instead of failing to record it.
func (s *Service) quarantineDigests(ctx context.Context, sha, reference string) (map[string]string, bool) {
	if reference == "" || reference == sha {
		return nil, false
	}
	invalid, err := s.Forge.Tree(ctx, sha)
	if err != nil {
		return nil, false
	}
	base, err := s.Forge.Tree(ctx, reference)
	if err != nil {
		return nil, false
	}
	// A deletion has no content to deny by digest: a descendant that still
	// lacks the file would pass. Record such a quarantine as unresolved so the
	// gate falls back to ancestry. The same applies when nothing differs.
	for path := range base {
		if _, ok := invalid[path]; !ok {
			return nil, false
		}
	}
	// Content the reference already carries at some path is not what the
	// commit introduced: a move or copy of it is left out, because the gate
	// denies a digest at any path and would otherwise deny the valid original.
	known := treeDigests(base)
	out := map[string]string{}
	for path, body := range invalid {
		if before, ok := base[path]; !ok || before != body {
			if digest := Digest([]byte(body)); !known[digest] {
				out[path] = digest
			}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// containsDigests reports whether a tree still carries any quarantined
// content, at any path.
func containsDigests(files map[string]string, digests map[string]string) bool {
	carried := treeDigests(files)
	for _, digest := range digests {
		if carried[digest] {
			return true
		}
	}
	return false
}

// treeDigests is the set of content digests a tree carries.
func treeDigests(files map[string]string) map[string]bool {
	out := make(map[string]bool, len(files))
	for _, body := range files {
		out[Digest([]byte(body))] = true
	}
	return out
}
