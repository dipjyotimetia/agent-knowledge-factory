package workflows

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"go.temporal.io/sdk/temporal"
)

// Hunks are validated against the pinned file, so they are applied there:
// hunk 1's new text containing hunk 2's old text must not capture hunk 2.
func TestProposalEditsApplyHunksAtTheirPinnedOffsets(t *testing.T) {
	pinned := "intro\nalpha line\nmiddle\nbeta line\nend\n"
	prepared := Prepared{Files: map[string]string{"guide.md": pinned}, Proposal: curator.Proposal{Edits: []curator.Edit{
		{Path: "guide.md", Old: "alpha line", New: "alpha line now names beta line"},
		{Path: "guide.md", Old: "beta line", New: "gamma line"},
	}}}
	files, _, err := proposalEdits(prepared)
	if err != nil {
		t.Fatal(err)
	}
	want := "intro\nalpha line now names beta line\nmiddle\ngamma line\nend\n"
	if files["guide.md"] != want {
		t.Fatalf("got %q, want %q", files["guide.md"], want)
	}
	overlap := prepared
	overlap.Proposal.Edits = []curator.Edit{{Path: "guide.md", Old: "alpha line\nmiddle", New: "x"}, {Path: "guide.md", Old: "middle\nbeta", New: "y"}}
	_, _, err = proposalEdits(overlap)
	if err == nil {
		t.Fatal("overlapping hunks were applied")
	}
	// The pinned tree and the proposal are fixed, so retrying cannot help.
	var app *temporal.ApplicationError
	if !errors.As(safeActivityError(t.Context(), err), &app) || !app.NonRetryable() {
		t.Fatalf("a proposal that does not apply is retried: %v", safeActivityError(t.Context(), err))
	}
}

// The title and body always fit the forge's limits, clipped on a character
// boundary, and a request that fits is unchanged so its digest is stable.
func TestPullRequestTextFitsTheForgeLimits(t *testing.T) {
	short := curator.Proposal{Claims: []curator.Claim{{Claim: "Use eventId", EvidenceIDs: []string{"e1"}}}}
	if prTitle(short) != "Knowledge: Use eventId" {
		t.Fatalf("short title changed: %q", prTitle(short))
	}
	if got := prBodyWith(short, "--- a/x\n", ""); !strings.HasSuffix(got, "\n```\n--- a/x\n```\n") {
		t.Fatalf("short body changed: %q", got)
	}
	long := curator.Proposal{Claims: []curator.Claim{{Claim: strings.Repeat("é", 400), EvidenceIDs: []string{"e1"}}}}
	title := prTitle(long)
	if len(title) > publish.MaxTitleBytes || !utf8.ValidString(title) || !strings.HasPrefix(title, "Knowledge: ") {
		t.Fatalf("title %d bytes valid=%v", len(title), utf8.ValidString(title))
	}
	body := prBodyWith(long, strings.Repeat("+ü line\n", 20000), "")
	if len(body) > publish.MaxBodyBytes || !utf8.ValidString(body) || !strings.Contains(body, "diff truncated") || !strings.HasSuffix(body, "```\n") {
		t.Fatalf("body %d bytes valid=%v", len(body), utf8.ValidString(body))
	}
	req := publish.Request{Title: title, Body: body, Files: map[string]string{"guide.md": "x"}}
	if err := publish.CheckRequestText(req); err != nil {
		t.Fatalf("clipped request refused: %v", err)
	}
}

// A primary or secondary rate limit is retryable with a backoff of at least
// what the forge asked for. A permission 403 stays final.
func TestRateLimitIsRetryableAndPermissionIsNot(t *testing.T) {
	var app *temporal.ApplicationError
	limited := safeActivityError(t.Context(), &publish.HTTPError{Method: "POST", Status: 403, RateLimited: true, RetryAfter: 2 * time.Minute})
	if !errors.As(limited, &app) || app.NonRetryable() || app.NextRetryDelay() != 2*time.Minute {
		t.Fatalf("rate limit: %v", limited)
	}
	quick := safeActivityError(t.Context(), &publish.HTTPError{Method: "GET", Status: 429, RateLimited: true})
	if !errors.As(quick, &app) || app.NonRetryable() || app.NextRetryDelay() != 30*time.Second {
		t.Fatalf("429: %v", quick)
	}
	refused := safeActivityError(t.Context(), &publish.HTTPError{Method: "POST", Status: 403})
	if !errors.As(refused, &app) || !app.NonRetryable() {
		t.Fatalf("permission 403: %v", refused)
	}
}

// A 403 is recognised by its typed status, also when wrapped, and a typed
// status other than 403 is not taken for one.
func TestPermissionDeniedReadsTypedStatus(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("curate: %w", &model.StatusError{Status: 403}), true},
		{&model.StatusError{Status: 500}, false},
		{fmt.Errorf("open: %w", &publish.HTTPError{Method: "POST", Status: 403}), true},
		{&publish.HTTPError{Method: "GET", Status: 404}, false},
		{fmt.Errorf("load evidence: %w", ingestion.MapStatus("contents", 403)), true},
		{ingestion.MapStatus("contents", 500), false},
		{fmt.Errorf("open: %w", &publish.InstallationTokenError{Status: 403}), true},
		{&publish.InstallationTokenError{Status: 500}, false},
		{&publish.InstallationTokenError{Status: 401}, false},
		// Text that only looks like a 403 is not read: every producer types
		// its status.
		{errors.New("github installation token: 403"), false},
		{errors.New("load evidence: contents: status 403: unauthorized"), false},
		{errors.New("database unavailable"), false},
	}
	for _, c := range cases {
		if got := permissionDenied(c.err); got != c.want {
			t.Errorf("permissionDenied(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// A 403 from the GitHub App token exchange is a credential problem, not a
// verdict on the request: it stays a non-retryable permission failure, which
// does not fail the gap, and is not taken for a forge refusal of the request.
func TestInstallationToken403IsAPermissionFailure(t *testing.T) {
	var app *temporal.ApplicationError
	got := safeActivityError(t.Context(), fmt.Errorf("create pull request: %w", &publish.InstallationTokenError{Status: 403}))
	if !errors.As(got, &app) || !app.NonRetryable() || app.Type() != "permission" || deterministic(got) {
		t.Fatalf("token 403: %v", got)
	}
	got = safeActivityError(t.Context(), &publish.InstallationTokenError{Status: 502})
	if !errors.As(got, &app) || app.NonRetryable() {
		t.Fatalf("token 502: %v", got)
	}
}

// The retry window rides out more than a minute of outage, within the
// ledger's step cap.
func TestActivityRetryWindow(t *testing.T) {
	policy := activityRetry()
	total, interval := time.Duration(0), policy.InitialInterval
	for range policy.MaximumAttempts - 1 {
		total += min(interval, policy.MaximumInterval)
		interval = time.Duration(float64(interval) * policy.BackoffCoefficient)
	}
	if total < time.Minute || total > 5*time.Minute {
		t.Fatalf("retry window = %s", total)
	}
	var steps time.Duration
	for attempt := int32(1); attempt < policy.MaximumAttempts; attempt++ {
		steps += investigationRetryDelay(attempt)
	}
	if steps < time.Minute {
		t.Fatalf("step retry window = %s", steps)
	}
}

// With findings in several files the reported rule is the first file's in
// path order, the same on every run.
func TestScanPullRequestReportsRuleInPathOrder(t *testing.T) {
	files := map[string]string{
		"a.md": "-----BEGIN " + "RSA PRIVATE KEY-----",
		"m.md": "plain text",
		"z.md": "AKIA" + strings.Repeat("Q", 16),
	}
	for range 20 {
		err := scanPullRequest("title", "body", files)
		if !errors.Is(err, publication.ErrRejected) || !strings.HasSuffix(err.Error(), ": private-key") {
			t.Fatalf("scanPullRequest = %v, want the private-key rule", err)
		}
	}
}
