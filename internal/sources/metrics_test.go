package sources_test

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

func gaugeValue(t *testing.T, name string) float64 {
	t.Helper()
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
	t.Fatalf("%s not exported", name)
	return 0
}

// A sync counts its outcome by provider and code, and resamples the access
// gauges: a failing credential raises the failure count, and the expiry time
// tracks the allowed source.
func TestSyncRecordsSourceMetrics(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root text")
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})
	okBefore := telemetry.SourceSyncRuns.Value("notion", "complete", "none")
	if res := mustSync(t, s, "wiki"); res.Outcome != "complete" {
		t.Fatalf("sync: %+v", res)
	}
	if got := telemetry.SourceSyncRuns.Value("notion", "complete", "none") - okBefore; got != 1 {
		t.Fatalf("complete runs grew by %d", got)
	}
	if v := gaugeValue(t, "akf_source_access_expires_timestamp_seconds"); v <= float64(r.clock().Unix()) {
		t.Fatalf("expiry gauge = %v, want a time after now", v)
	}
	if v := gaugeValue(t, "akf_sources_denied"); v != 0 {
		t.Fatalf("denied = %v", v)
	}

	f.mu.Lock()
	f.status = http.StatusUnauthorized
	f.mu.Unlock()
	failBefore := telemetry.SourceSyncRuns.Value("notion", "failed", "unauthorized")
	for range 2 {
		if res := mustSync(t, s, "wiki"); res.Outcome != "failed" || res.Code != "unauthorized" {
			t.Fatalf("sync with a revoked token: %+v", res)
		}
	}
	if got := telemetry.SourceSyncRuns.Value("notion", "failed", "unauthorized") - failBefore; got != 2 {
		t.Fatalf("unauthorized runs grew by %d", got)
	}
	if v := gaugeValue(t, "akf_source_max_consecutive_failures"); v < 2 {
		t.Fatalf("consecutive failures gauge = %v", v)
	}
}
