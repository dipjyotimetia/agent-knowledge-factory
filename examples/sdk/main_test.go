package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// 37-F: the sample agent runs against its mock transport with synthetic data
// and needs no credential. It reads context, survives a release change by
// restarting deliberately, uses what it read, and reports its run.
func Test37F_ExampleRunsAgainstMockTransport(t *testing.T) {
	t.Setenv("AKF_BASE_URL", "")
	t.Setenv("AKF_TOKEN", "")
	var out bytes.Buffer
	m := &mock{}
	if err := run(context.Background(), &out, m); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"run run-", "the active release changed; restarting", "kb://example/limits @ 2222222", "10,000 AUD"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output lacks %q:\n%s", want, text)
		}
	}
	if m.reads != 3 {
		t.Fatalf("reads = %d (first, rejected after the move, restarted)", m.reads)
	}
}
