package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
)

// errInvalidProcedureSkill marks a proposal whose skill breaks the KF-30 rules.
// Only this error turns a proposal into insufficient evidence; a database or
// filesystem error is returned as is so the activity retries.
var errInvalidProcedureSkill = errors.New("invalid procedure skill")

// vetProcedureSkills applies the mined-skill rules (KF-30) to every skill that
// declares itself mined, and to every skill a procedure gap creates. A skill an
// existing procedure gap only extends keeps the structure it already had: the
// added text still had to ground against an authoritative quote. Nothing here
// runs a skill.
func (s *Steps) vetProcedureSkills(ctx context.Context, prepared Prepared, loaded []*skills.Skill, root string) error {
	procedureGap := false
	if s.Procedures != nil && prepared.GapID != "" {
		found, err := s.Procedures.IsProcedureGap(ctx, prepared.GapID)
		if err != nil {
			return err
		}
		procedureGap = found
	}
	created := map[string]bool{}
	if procedureGap {
		for _, edit := range prepared.Proposal.Edits {
			if edit.Old == "" && strings.HasSuffix(edit.Path, "/SKILL.md") {
				created[strings.TrimSuffix(edit.Path, "/SKILL.md")] = true
			}
		}
	}
	for _, skill := range loaded {
		rel, err := filepath.Rel(root, skill.Dir)
		if err != nil {
			return err
		}
		if !skills.IsProcedureSkill(skill) && !created[filepath.ToSlash(rel)] {
			continue
		}
		for _, d := range skills.ValidateProcedure(skill) {
			if d.Severity == skills.SeverityError {
				return fmt.Errorf("%w: proposed procedure skill %s is not valid: %s", errInvalidProcedureSkill, skill.Name, d.Message)
			}
		}
	}
	return nil
}

// vetProposedSkills rebuilds every skill directory the proposal touches from
// the proposed file map and applies vetProcedureSkills to it. It runs in the
// Prepare activity, before a proposal is stored or a pull request is opened, so
// a mined skill that breaks the KF-30 rules never reaches a reviewer. The
// publication gate repeats the tag-based half of this check on every release.
func (s *Steps) vetProposedSkills(ctx context.Context, prepared Prepared) error {
	dirs := map[string]bool{}
	for _, edit := range prepared.Proposal.Edits {
		if dir, ok := skillDir(edit.Path); ok {
			dirs[dir] = true
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	proposed := make(map[string]string, len(prepared.Files))
	for path, body := range prepared.Files {
		proposed[path] = body
	}
	changed, _, err := proposalEdits(prepared)
	if err != nil {
		return err
	}
	for path, body := range changed {
		proposed[path] = body
	}
	root, err := os.MkdirTemp("", "akf-skill-vet-")
	if err != nil {
		return err
	}
	defer func() {
		// Best effort: a leftover scratch directory holds only proposed skill
		// text and does not affect the verdict.
		if err := os.RemoveAll(root); err != nil {
			slog.WarnContext(ctx, "skill vet scratch directory not removed", "error_type", fmt.Sprintf("%T", err))
		}
	}()
	for path, body := range proposed {
		dir, ok := skillDir(path)
		if !ok || !dirs[dir] || !publish.SafeTreePath(path) {
			continue
		}
		target := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
			return err
		}
	}
	var loaded []*skills.Skill
	for dir := range dirs {
		skill, err := skills.Load(filepath.Join(root, filepath.FromSlash(dir)))
		if err != nil {
			return fmt.Errorf("%w: proposed skill %s cannot be loaded: %w", errInvalidProcedureSkill, dir, err)
		}
		loaded = append(loaded, skill)
	}
	return s.vetProcedureSkills(ctx, prepared, loaded, root)
}

// skillDir returns the skill directory ("skills/<name>") a path belongs to.
func skillDir(path string) (string, bool) {
	parts := strings.Split(path, "/")
	if len(parts) < 3 || parts[0] != "skills" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "/" + parts[1], true
}
