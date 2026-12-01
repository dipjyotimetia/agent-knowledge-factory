package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// ErrUnprotected means the default branch ruleset is missing or the App can bypass it.
var ErrUnprotected = errors.New("branch ruleset does not block the app")

type branchRule struct {
	Type      string `json:"type"`
	RulesetID int64  `json:"ruleset_id"`
}

// VerifyNoBypass reads the rules that apply to the default branch and the
// rulesets that own them. The branch must require a pull request and block
// force pushes, and the App's own view of each ruleset must report that it
// can never bypass. Classic branch protection is not visible here.
func (g *GitHub) VerifyNoBypass(ctx context.Context) error {
	branch, err := g.branch()
	if err != nil {
		return err
	}
	raw, status, err := g.requestRaw(ctx, http.MethodGet, g.repoPath("/rules/branches/"+url.PathEscape(branch)), nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("%w: branch rules not found", ErrUnprotected)
	}
	if status != http.StatusOK {
		return fmt.Errorf("%w: branch rules status %d", ErrUnprotected, status)
	}
	var rules []branchRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return fmt.Errorf("%w: branch rules", ErrUnprotected)
	}
	have := map[string]bool{}
	ids := map[int64]struct{}{}
	for _, rule := range rules {
		have[rule.Type] = true
		if rule.RulesetID != 0 {
			ids[rule.RulesetID] = struct{}{}
		}
	}
	var missing []string
	for _, name := range []string{"pull_request", "non_fast_forward"} {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: missing %s", ErrUnprotected, strings.Join(missing, ","))
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: no ruleset", ErrUnprotected)
	}
	ordered := make([]int64, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	for _, id := range ordered {
		raw, status, err := g.requestRaw(ctx, http.MethodGet, g.repoPath(fmt.Sprintf("/rulesets/%d", id)), nil)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return fmt.Errorf("%w: ruleset %d not found", ErrUnprotected, id)
		}
		if status != http.StatusOK {
			return fmt.Errorf("%w: ruleset %d status %d", ErrUnprotected, id, status)
		}
		var body struct {
			Bypass string `json:"current_user_can_bypass"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return fmt.Errorf("%w: ruleset %d", ErrUnprotected, id)
		}
		if body.Bypass != "never" {
			return fmt.Errorf("%w: ruleset %d bypass %s", ErrUnprotected, id, body.Bypass)
		}
	}
	return nil
}
