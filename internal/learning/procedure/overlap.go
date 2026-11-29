package procedure

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// SkillSummary is what overlap matching needs from an approved skill.
type SkillSummary struct {
	URI         string
	Path        string
	Name        string
	Description string
	Tags        []string
	Body        string
}

// SkillCatalog lists the approved skills of the active release. It returns the
// release it read, so a stored overlap can be recognised as stale.
type SkillCatalog interface {
	PublishedSkills(ctx context.Context, tx pgx.Tx, workspace string) (release string, skills []SkillSummary, err error)
}

// DBCatalog reads approved skills from the search index of the active
// release. A skill of a staged or superseded release is never listed.
type DBCatalog struct{}

// PublishedSkills implements SkillCatalog.
func (DBCatalog) PublishedSkills(ctx context.Context, tx pgx.Tx, workspace string) (string, []SkillSummary, error) {
	var sha string
	if err := tx.QueryRow(ctx, `SELECT published_sha FROM workspaces WHERE id=$1`, workspace).Scan(&sha); err != nil {
		return "", nil, err
	}
	if sha == "" {
		return "", nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT uri, path, title, description, left(body, 8000), metadata FROM knowledge_items
		WHERE workspace_id=$1 AND git_sha=$2 AND item_type='skill' AND approved AND coalesce(superseded_by,'')='' ORDER BY uri LIMIT 200`, workspace, sha)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var out []SkillSummary
	for rows.Next() {
		var s SkillSummary
		var meta []byte
		if err := rows.Scan(&s.URI, &s.Path, &s.Name, &s.Description, &s.Body, &meta); err != nil {
			return "", nil, err
		}
		var decoded struct {
			Metadata map[string]string `json:"metadata"`
		}
		if json.Unmarshal(meta, &decoded) == nil {
			s.Tags = tagList(decoded.Metadata["tags"])
		}
		out = append(out, s)
	}
	return sha, out, rows.Err()
}

func tagList(raw string) []string {
	var out []string
	for _, t := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '[' || r == ']' }) {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Overlap is one existing skill that may already cover a candidate.
type Overlap struct {
	URI    string   `json:"uri"`
	Path   string   `json:"path"`
	Score  int      `json:"score"`
	Strong bool     `json:"strong"`
	Why    []string `json:"why"`
}

// Overlap weights. Matching is on the task words, the tags and the tool names
// of the steps. It is plain token matching and has no model in it.
const (
	overlapTitle  = 3
	overlapTag    = 2
	overlapStep   = 3
	overlapStrong = 6
	maxRefs       = 5
)

var wordSplit = regexp.MustCompile(`[^a-z0-9]+`)

func words(s string) []string {
	var out []string
	for _, w := range wordSplit.Split(strings.ToLower(s), -1) {
		if len(w) >= 3 {
			out = append(out, w)
		}
	}
	return out
}

func wordSet(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, w := range words(s) {
		out[w] = struct{}{}
	}
	return out
}

// FindOverlaps scores skills against a candidate by deterministic title, tag and
// step matching. A skill is a strong overlap when it names the same task words
// in its name and covers at least half of the steps, or when its name equals the
// candidate slug. The result is ordered by score then URI.
func FindOverlaps(task string, steps []ActionShape, skills []SkillSummary) []Overlap {
	slug := Slug(task)
	taskWords := words(task)
	var out []Overlap
	for _, sk := range skills {
		var why []string
		score := 0
		nameWords := wordSet(sk.Name + " " + sk.Path)
		hit := 0
		for _, w := range taskWords {
			if _, ok := nameWords[w]; ok {
				hit++
			}
		}
		if sk.Name == slug {
			score += overlapStrong
			why = append(why, "same-slug")
		} else if hit > 0 {
			score += overlapTitle * min(hit, 2)
			why = append(why, "title")
		}
		tagHit := 0
		tags := map[string]struct{}{}
		for _, t := range sk.Tags {
			tags[t] = struct{}{}
		}
		for _, w := range taskWords {
			if _, ok := tags[w]; ok {
				tagHit++
			}
		}
		if tagHit > 0 {
			score += overlapTag * min(tagHit, 2)
			why = append(why, "tag")
		}
		covered := 0
		bodyWords := wordSet(sk.Body + " " + sk.Description)
		for _, st := range steps {
			if mentions(sk.Body, st.Tool) || mentionsWords(bodyWords, st.Tool) {
				covered++
			}
		}
		if covered > 0 {
			score += overlapStep * covered
			why = append(why, "steps")
		}
		if score == 0 {
			continue
		}
		strong := sk.Name == slug || (covered*2 >= len(steps) && len(steps) > 0 && hit > 0)
		out = append(out, Overlap{URI: sk.URI, Path: sk.Path, Score: score, Strong: strong, Why: why})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].URI < out[j].URI
	})
	if len(out) > maxRefs {
		out = out[:maxRefs]
	}
	return out
}

// mentions reports whether text names a tool as a whole token.
func mentions(text, tool string) bool {
	re, err := regexp.Compile(`(?i)(^|[^a-z0-9])` + regexp.QuoteMeta(tool) + `([^a-z0-9]|$)`)
	return err == nil && re.MatchString(strings.ReplaceAll(text, "-", "_"))
}

func mentionsWords(set map[string]struct{}, tool string) bool {
	parts := strings.Split(tool, "_")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if len(p) < 3 {
			continue
		}
		if _, ok := set[p]; !ok {
			return false
		}
	}
	return true
}

// Slug derives the stable skill slug of a task: lowercase words joined by
// hyphens, bounded to 8 words. The same task always gives the same slug.
func Slug(task string) string {
	var parts []string
	for _, w := range wordSplit.Split(strings.ToLower(task), -1) {
		if w != "" {
			parts = append(parts, w)
		}
	}
	if len(parts) > 8 {
		parts = parts[:8]
	}
	slug := strings.Join(parts, "-")
	if len(slug) > 64 {
		slug = strings.TrimRight(slug[:64], "-")
	}
	return slug
}

// refreshOverlap records the existing skills that overlap a candidate. It reads
// only the approved skills of the active release, and rereads when the release
// changed.
func (h Hook) refreshOverlap(ctx context.Context, tx pgx.Tx, workspace, candidate, task string, rawSteps []byte) error {
	var stored string
	if err := tx.QueryRow(ctx, `SELECT overlap_sha FROM procedure_candidates WHERE workspace_id=$1 AND candidate_id=$2`, workspace, candidate).Scan(&stored); err != nil {
		return err
	}
	release, skills, err := h.Catalog.PublishedSkills(ctx, tx, workspace)
	if err != nil {
		return err
	}
	if release == stored {
		return nil
	}
	var steps []ActionShape
	if err := json.Unmarshal(rawSteps, &steps); err != nil {
		return err
	}
	refs := []string{}
	for _, o := range FindOverlaps(task, steps, skills) {
		refs = append(refs, o.URI)
	}
	_, err = tx.Exec(ctx, `UPDATE procedure_candidates SET existing_skill_refs=$3, overlap_sha=$4 WHERE workspace_id=$1 AND candidate_id=$2`,
		workspace, candidate, refs, release)
	return err
}
