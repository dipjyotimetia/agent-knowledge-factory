package index

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

// LifecycleView is the lifecycle metadata a reader sees (KF-33). Every field is
// metadata. None of it is a permission and none of it is authority.
type LifecycleView struct {
	Owner         string   `json:"owner,omitempty"`
	Domain        string   `json:"domain,omitempty"`
	Entity        string   `json:"entity,omitempty"`
	Scope         string   `json:"scope"`
	ValidFrom     string   `json:"valid_from,omitempty"`
	ValidUntil    string   `json:"valid_until,omitempty"`
	ReviewDue     string   `json:"review_due,omitempty"`
	LastReviewed  string   `json:"last_reviewed,omitempty"`
	Supersedes    []string `json:"supersedes,omitempty"`
	Criticality   string   `json:"criticality"`
	PolicyVersion string   `json:"policy_version"`
	Complete      bool     `json:"complete"`
	Missing       []string `json:"missing,omitempty"`
}

// lifecycleServedSQL is the read-time lifecycle check. It sits in the same
// statement as the read, beside the source check, and applies to every read
// path: published, pinned baseline, private candidate and fixture. now is the
// parameter number of the caller's clock.
//
//   - knowledge_lifecycle_ok denies a narrower or unreadable scope, an interval
//     that has not started or has ended, and a stale critical item.
//   - knowledge_withdrawn denies an operator-withdrawn URI in every release. A
//     private candidate read denies only the unchanged text, so that a
//     remediation can be evaluated before it is promoted.
func lifecycleServedSQL(now int) string {
	return fmt.Sprintf(`
			  AND knowledge_lifecycle_ok(ki.metadata, $%d)
			  AND NOT knowledge_withdrawn(ki.workspace_id, ki.uri, ki.title, ki.description, ki.body, $2::text <> 'candidate')`, now)
}

// attachLifecycle adds the stored lifecycle view, the overdue warning and the
// read-time stale decision. A block that does not decode is a read failure: the
// item is not served.
func attachLifecycle(hit *Hit, meta []byte, now time.Time) bool {
	var wrapper struct {
		Lifecycle  json.RawMessage `json:"lifecycle"`
		StaleAfter string          `json:"stale_after"`
	}
	if err := json.Unmarshal(meta, &wrapper); err != nil {
		return false
	}
	if wrapper.StaleAfter != "" {
		at, err := time.Parse(time.RFC3339Nano, wrapper.StaleAfter)
		if err != nil || !now.Before(at) {
			hit.Stale = true
		}
	}
	if hit.Stale {
		hit.Warnings = appendUnique(hit.Warnings, "stale")
	}
	if len(wrapper.Lifecycle) == 0 {
		return true
	}
	var st lifecycle.Stored
	if err := json.Unmarshal(wrapper.Lifecycle, &st); err != nil {
		return false
	}
	hit.Lifecycle = &LifecycleView{Owner: st.Owner, Domain: st.Domain, Entity: st.Entity, Scope: st.Scope, ValidFrom: st.ValidFrom, ValidUntil: st.ValidUntil,
		ReviewDue: st.ReviewDue, LastReviewed: st.LastReviewed, Supersedes: st.Supersedes, Criticality: st.Criticality, PolicyVersion: st.PolicyVersion,
		Complete: st.Complete, Missing: st.Missing}
	if st.ReviewDue != "" && lifecycle.ReviewOverdue(st.ReviewDue, now) {
		hit.Warnings = appendUnique(hit.Warnings, "review-overdue")
	}
	return true
}

// checkLifecycle refuses a tree with a structural lifecycle error: a malformed
// interval or scope, a dangling or cyclic supersedes reference, a duplicate
// stable URI or id. Completeness of a new item belongs to the publication gate,
// which knows the baseline.
func (s *Service) checkLifecycle(bundle *okf.Bundle, loaded []*skills.Skill) error {
	dirs := make([]string, 0, len(loaded))
	for _, sk := range loaded {
		rel, err := filepath.Rel(bundle.Root, sk.Dir)
		if err != nil {
			rel = sk.Name
		}
		dirs = append(dirs, filepath.ToSlash(rel))
	}
	items := lifecycle.BundleItems(bundle, dirs, nil)
	if errs := lifecycle.Errors(lifecycle.Check(items, lifecycle.CheckOptions{Policy: s.Lifecycle})); len(errs) > 0 {
		return fmt.Errorf("lifecycle metadata is invalid: %s: %s", errs[0].Path, errs[0].Code)
	}
	return nil
}
