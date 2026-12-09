package telemetry_test

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// Every akf_* metric an alert or recording rule names is one this process
// family exports, so a renamed instrument cannot silently disable an alert.
func TestAlertRulesReferenceExportedMetrics(t *testing.T) {
	raw, err := os.ReadFile("../../../deployments/monitoring/prometheus-rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	exported := map[string]bool{}
	for line := range strings.SplitSeq(out.String(), "\n") {
		if rest, ok := strings.CutPrefix(line, "# TYPE "); ok {
			exported[strings.Fields(rest)[0]] = true
		}
	}
	for _, name := range regexp.MustCompile(`\bakf_[a-z0-9_]+`).FindAllString(string(raw), -1) {
		base := name
		for _, suffix := range []string{"_bucket", "_count", "_sum"} {
			if trimmed, ok := strings.CutSuffix(name, suffix); ok && exported[trimmed] {
				base = trimmed
			}
		}
		if !exported[base] {
			t.Errorf("rule references %s, which no instrument exports", name)
		}
	}
	for _, want := range []string{"akf_source_max_consecutive_failures", "akf_source_access_expires_timestamp_seconds", "akf_sources_denied"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("no rule uses %s", want)
		}
	}
}
