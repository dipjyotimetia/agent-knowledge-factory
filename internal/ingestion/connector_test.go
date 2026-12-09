package ingestion_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

func TestMapTransportErr(t *testing.T) {
	transport := &safehttp.TransportError{Reason: "network"}
	cases := []struct {
		name string
		err  error
		is   []error
	}{
		{"rate limit", &safehttp.RateLimitError{}, []error{ingestion.ErrRateLimited}},
		{"policy", fmt.Errorf("%w: address", safehttp.ErrNotAllowed), []error{ingestion.ErrNotAllowlisted, safehttp.ErrNotAllowed}},
		{"too large", safehttp.ErrTooLarge, []error{ingestion.ErrContentRejected}},
		{"budget", ingestion.ErrBudgetExhausted, []error{ingestion.ErrBudgetExhausted}},
		{"canceled", context.Canceled, []error{context.Canceled}},
		{"deadline", context.DeadlineExceeded, []error{context.DeadlineExceeded}},
		{"transport", transport, []error{ingestion.ErrUnavailable, transport}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ingestion.MapTransportErr(tc.err)
			for _, want := range tc.is {
				if !errors.Is(got, want) {
					t.Fatalf("MapTransportErr(%v) = %v, not %v", tc.err, got, want)
				}
			}
		})
	}
	if ingestion.MapTransportErr(nil) != nil {
		t.Fatal("nil error mapped to non-nil")
	}
}

// A transient failure is never a denial, even when it also wraps a refusal.
func TestClassifyPermission(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		denied  bool
		status  ingestion.PermissionStatus
		wantErr bool
	}{
		{"rate limited and denied", fmt.Errorf("%w: %w", ingestion.ErrRateLimited, ingestion.ErrNotFound), true, "", true},
		{"budget", ingestion.ErrBudgetExhausted, true, "", true},
		{"canceled", context.Canceled, true, "", true},
		{"confirmed denial", ingestion.ErrNotFound, true, ingestion.PermissionDenied, false},
		{"other unauthorized", ingestion.ErrUnauthorized, false, "", true},
		{"outage", ingestion.ErrUnavailable, false, ingestion.PermissionUnknown, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, err := ingestion.ClassifyPermission(ingestion.PermissionState{}, tc.err, tc.denied)
			if (err != nil) != tc.wantErr || state.Status != tc.status {
				t.Fatalf("got %+v %v", state, err)
			}
		})
	}
}

func TestMapStatus(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{401, ingestion.ErrUnauthorized},
		{403, ingestion.ErrUnauthorized},
		{429, ingestion.ErrRateLimited},
		{404, ingestion.ErrUnavailable},
		{400, ingestion.ErrUnavailable},
		{503, ingestion.ErrUnavailable},
	}
	for _, tc := range cases {
		err := ingestion.MapStatus("provider", tc.status)
		if !errors.Is(err, tc.want) {
			t.Errorf("MapStatus(%d) = %v, want %v", tc.status, err, tc.want)
		}
		if errors.Is(err, ingestion.ErrNotFound) {
			t.Errorf("MapStatus(%d) is ErrNotFound", tc.status)
		}
	}
}

func TestRedactedNeverHoldsTheToken(t *testing.T) {
	got := ingestion.Redacted("x.Config", "src", "ghp_secret")
	if got != `x.Config{SourceID:"src" Token:[redacted]}` {
		t.Fatalf("Redacted = %s", got)
	}
	if got := ingestion.Redacted("x.Config", "src", ""); got != `x.Config{SourceID:"src" Token:[unset]}` {
		t.Fatalf("Redacted unset = %s", got)
	}
}
