package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
)

// ErrNotReviewable means the pull request is not an open curator pull request,
// so reviewers are not requested on it.
var ErrNotReviewable = errors.New("pull request is not an open curator pull request")

// ReviewerRequest names the people and teams asked to review a pull request.
type ReviewerRequest struct {
	Number        int
	Reviewers     []string
	TeamReviewers []string
}

// ReviewerRequester asks for reviewers on an open curator pull request. It is
// the only forge write of review escalation. It never approves, closes or
// merges. It is a separate interface, like the auto-merge one, so Publisher
// and Forge are unchanged.
type ReviewerRequester interface {
	RequestReviewers(context.Context, ReviewerRequest) error
}

var (
	_ ReviewerRequester = (*GitHub)(nil)
	_ ReviewerRequester = (*Memory)(nil)
)

// RequestReviewers asks GitHub for reviewers on an open curator pull request.
// A request with no reviewers and no teams does nothing.
func (g *GitHub) RequestReviewers(ctx context.Context, req ReviewerRequest) error {
	if req.Number <= 0 {
		return ErrNotReviewable
	}
	if len(req.Reviewers) == 0 && len(req.TeamReviewers) == 0 {
		return nil
	}
	pr, err := g.PullRequest(ctx, req.Number)
	if err != nil {
		return err
	}
	if pr.State != "open" || pr.MergeSHA != "" || !curatorBranch.MatchString(pr.Branch) {
		return ErrNotReviewable
	}
	body := map[string][]string{"reviewers": nonNil(req.Reviewers), "team_reviewers": nonNil(req.TeamReviewers)}
	_, err = g.getJSON(ctx, http.MethodPost, g.repoPath(fmt.Sprintf("/pulls/%d/requested_reviewers", req.Number)), body)
	return err
}

// RequestReviewers records the request on an open fixture pull request.
func (m *Memory) RequestReviewers(_ context.Context, req ReviewerRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	pr, ok := m.prs[req.Number]
	if !ok || pr.merged {
		return ErrNotReviewable
	}
	if len(req.Reviewers) == 0 && len(req.TeamReviewers) == 0 {
		return nil
	}
	if m.reviewers == nil {
		m.reviewers = map[int]ReviewerRequest{}
	}
	m.reviewers[req.Number] = ReviewerRequest{Number: req.Number, Reviewers: slices.Clone(req.Reviewers), TeamReviewers: slices.Clone(req.TeamReviewers)}
	return nil
}

// RequestedReviewers returns what RequestReviewers recorded for a fixture pull
// request, for tests.
func (m *Memory) RequestedReviewers(number int) (ReviewerRequest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	req, ok := m.reviewers[number]
	return req, ok
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// pullReviewersPath is the one review-escalation write the GitHub request
// allowlist permits.
var pullReviewersPath = regexp.MustCompile(`^/repos/[^/]+/[^/]+/pulls/[1-9][0-9]*/requested_reviewers$`)
