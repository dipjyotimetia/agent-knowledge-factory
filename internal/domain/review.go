package domain

import "errors"

// ReviewSignal is what a human did to a pull request. Merged is not trusted
// until the default branch head matches MergeSHA. The field names are the
// Temporal payload names and must stay stable.
//
// Actor, Role, RequestID and Reason attribute a decision made through the
// API. A rejection is persisted with them, in the API request, before the
// workflow is woken; the workflow signal itself carries no decision data.
type ReviewSignal struct {
	Merged      bool
	Rejected    bool
	HeadChanged bool
	MergeSHA    string
	HeadSHA     string
	Reason      string
	Actor       string `json:",omitempty"`
	Role        string `json:",omitempty"`
	RequestID   string `json:",omitempty"`
}

// MaxReviewReason bounds the reason a reviewer gives with a decision.
const MaxReviewReason = 1000

var (
	// ErrNoReview means the gap has no curator proposal that a reviewer can
	// decide: none was opened, or its attempt ended without a pull request.
	ErrNoReview = errors.New("no curator proposal awaits review for this gap")
	// ErrReviewClosed means the proposal was already merged, so it can no
	// longer be rejected.
	ErrReviewClosed = errors.New("the proposal under review was already merged")
)
