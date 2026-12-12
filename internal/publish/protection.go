package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// ErrUnprotected means the default branch ruleset is missing, the App can bypass
// it, or auto-merge is enabled without the non-skill rules.
var ErrUnprotected = errors.New("branch ruleset does not block the app")

// RulesPolicy is what the worker asks the ruleset check to prove.
// AutoMergeNonSkill adds the checks that make opt-in auto-merge safe.
// It never grants the App a bypass.
type RulesPolicy struct {
	AutoMergeNonSkill bool
}

// statusDetail keeps an error's text and adds the forge's typed status, so
// callers read the status with errors.AsType[*HTTPError] instead of parsing
// the message. errors.Is still finds every error err wraps.
type statusDetail struct {
	err    error
	status *HTTPError
}

func (e *statusDetail) Error() string   { return e.err.Error() }
func (e *statusDetail) Unwrap() []error { return []error{e.err, e.status} }

// withStatus attaches the status of a forge call to err without changing its
// text.
func withStatus(err error, method string, status int) error {
	return &statusDetail{err: err, status: &HTTPError{Method: method, Status: status}}
}

type branchRule struct {
	Type       string          `json:"type"`
	RulesetID  int64           `json:"ruleset_id"`
	Parameters json.RawMessage `json:"parameters"`
}

// VerifyNoBypass reads the rules that apply to the default branch and the
// rulesets that own them. The branch must require a pull request and block
// force pushes, and the App's own view of each ruleset must report that it
// can never bypass. Classic branch protection is not visible here.
func (g *GitHub) VerifyNoBypass(ctx context.Context) error {
	return g.VerifyPublicationRules(ctx, RulesPolicy{})
}

// VerifyPublicationRules is VerifyNoBypass, plus the non-skill auto-merge
// rules when that policy is on. The App must still be unable to bypass.
// GitHub cannot scope a bypass to file paths, so a bypass is never accepted.
func (g *GitHub) VerifyPublicationRules(ctx context.Context, policy RulesPolicy) error {
	rules, err := g.branchRules(ctx)
	if err != nil {
		return err
	}
	have := map[string]branchRule{}
	ids := map[int64]struct{}{}
	for _, rule := range rules {
		have[rule.Type] = rule
		if rule.RulesetID != 0 {
			ids[rule.RulesetID] = struct{}{}
		}
	}
	var missing []string
	for _, name := range []string{"pull_request", "non_fast_forward"} {
		if _, ok := have[name]; !ok {
			missing = append(missing, name)
		}
	}
	if policy.AutoMergeNonSkill {
		if _, ok := have["required_status_checks"]; !ok {
			missing = append(missing, "required_status_checks")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: missing %s", ErrUnprotected, strings.Join(missing, ","))
	}
	if !policy.AutoMergeNonSkill {
		if err := checkHumanReviewRule(have["pull_request"]); err != nil {
			return err
		}
	}
	if policy.AutoMergeNonSkill {
		if err := checkPullRequestRule(have["pull_request"]); err != nil {
			return err
		}
		if err := checkStatusRule(have["required_status_checks"]); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("%w: no ruleset", ErrUnprotected)
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		raw, status, err := g.requestRaw(ctx, http.MethodGet, g.repoPath(fmt.Sprintf("/rulesets/%d", id)), nil)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return fmt.Errorf("%w: ruleset %d not found", ErrUnprotected, id)
		}
		if status != http.StatusOK {
			return withStatus(fmt.Errorf("%w: ruleset %d status %d", ErrUnprotected, id, status), http.MethodGet, status)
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
	if policy.AutoMergeNonSkill {
		return g.verifyCodeOwners(ctx)
	}
	return nil
}

func (g *GitHub) branchRules(ctx context.Context) ([]branchRule, error) {
	branch, err := g.branch()
	if err != nil {
		return nil, err
	}
	raw, status, err := g.requestRaw(ctx, http.MethodGet, g.repoPath("/rules/branches/"+url.PathEscape(branch)), nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("%w: branch rules not found", ErrUnprotected)
	}
	if status != http.StatusOK {
		return nil, withStatus(fmt.Errorf("%w: branch rules status %d", ErrUnprotected, status), http.MethodGet, status)
	}
	var rules []branchRule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, fmt.Errorf("%w: branch rules", ErrUnprotected)
	}
	return rules, nil
}

func checkPullRequestRule(rule branchRule) error {
	var params struct {
		Approvals int  `json:"required_approving_review_count"`
		Owners    bool `json:"require_code_owner_review"`
	}
	if len(rule.Parameters) == 0 || json.Unmarshal(rule.Parameters, &params) != nil {
		return fmt.Errorf("%w: pull request rule has no parameters", ErrUnprotected)
	}
	if !params.Owners {
		return fmt.Errorf("%w: code owner review is not required", ErrUnprotected)
	}
	if params.Approvals != 0 {
		return fmt.Errorf("%w: required approvals must be 0 so non-skill changes are not waiting on a blanket review", ErrUnprotected)
	}
	return nil
}

// checkHumanReviewRule is the pull request rule with auto-merge off: a person
// must approve every change, either as a counted approval or as a code owner.
// A pull request rule that requires neither lets any status-green PR merge.
func checkHumanReviewRule(rule branchRule) error {
	var params struct {
		Approvals int  `json:"required_approving_review_count"`
		Owners    bool `json:"require_code_owner_review"`
	}
	if len(rule.Parameters) == 0 || json.Unmarshal(rule.Parameters, &params) != nil {
		return fmt.Errorf("%w: pull request rule has no parameters", ErrUnprotected)
	}
	if params.Approvals < 1 && !params.Owners {
		return fmt.Errorf("%w: the pull request rule requires no approving review", ErrUnprotected)
	}
	return nil
}

func checkStatusRule(rule branchRule) error {
	var params struct {
		Checks []struct {
			Context string `json:"context"`
		} `json:"required_status_checks"`
	}
	if len(rule.Parameters) == 0 || json.Unmarshal(rule.Parameters, &params) != nil || len(params.Checks) == 0 || strings.TrimSpace(params.Checks[0].Context) == "" {
		return fmt.Errorf("%w: required status checks are empty", ErrUnprotected)
	}
	return nil
}
