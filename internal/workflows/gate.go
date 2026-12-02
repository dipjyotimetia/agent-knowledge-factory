package workflows

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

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
				return fmt.Errorf("proposed procedure skill %s is not valid: %s", skill.Name, d.Message)
			}
		}
	}
	return nil
}
