package config

import (
	"errors"
	"regexp"
	"time"
)

// Review is the review service level of a curator pull request. It is off by
// default: with escalate_after unset the review wait keeps its earlier
// behaviour (hourly checks, the reminder and parking of
// curation.review_reminder and curation.review_expiry).
//
// With escalate_after set, a pull request still in review that long after it
// was opened is escalated once: an audit event is written and, when reviewers
// or team_reviewers are configured, those reviewers are requested on the pull
// request. Escalation never closes, merges or approves anything.
type Review struct {
	// EscalateAfter is a Go duration such as 72h. Empty or 0 is off.
	EscalateAfter string `yaml:"escalate_after"`
	// Reviewers are GitHub logins requested at escalation.
	Reviewers []string `yaml:"reviewers"`
	// TeamReviewers are GitHub team slugs requested at escalation.
	TeamReviewers []string `yaml:"team_reviewers"`
}

var (
	reviewerLogin = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	reviewerTeam  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
)

// Escalation returns the escalation deadline. Zero means off.
func (r Review) Escalation() (time.Duration, error) {
	if r.EscalateAfter == "" || r.EscalateAfter == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(r.EscalateAfter)
	if err != nil || d < 0 {
		return 0, errors.New("review.escalate_after must be a non-negative duration such as 72h")
	}
	if d > 0 && d < time.Hour {
		return 0, errors.New("review.escalate_after must be at least 1h")
	}
	return d, nil
}

// Validate checks the settings.
func (r Review) Validate() error {
	d, err := r.Escalation()
	if err != nil {
		return err
	}
	if d == 0 && (len(r.Reviewers) > 0 || len(r.TeamReviewers) > 0) {
		return errors.New("review.reviewers and review.team_reviewers need review.escalate_after")
	}
	if len(r.Reviewers)+len(r.TeamReviewers) > 15 {
		return errors.New("review allows at most 15 reviewers and teams in total")
	}
	for _, login := range r.Reviewers {
		if !reviewerLogin.MatchString(login) {
			return errors.New("review.reviewers entries must be GitHub logins")
		}
	}
	for _, team := range r.TeamReviewers {
		if !reviewerTeam.MatchString(team) {
			return errors.New("review.team_reviewers entries must be GitHub team slugs")
		}
	}
	return nil
}
