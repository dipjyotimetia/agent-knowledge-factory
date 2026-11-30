package config_test

import (
	"strings"
	"testing"
	"time"
)

// 36-E: the learning metrics settings only tighten or label the report. Absent
// settings give documented defaults, there is no price list, and a bad setting is
// an error, never a silent default.
func Test36MetricsConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := loadYAML(t, base)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Metrics.Resolved()
	if got.MinSample != 20 || got.MinReplayPairs != 10 || got.FollowUpDays != 30 || got.SuppressBreakdownBelow != 5 || got.Timeout() != 5*time.Second || got.Tariff != nil {
		t.Fatalf("defaults %+v", got)
	}
	ok := base + "metrics:\n  min_sample: 30\n  follow_up_days: 14\n  query_timeout: 10s\n  tariff:\n    version: t-1\n    currency: USD\n    input_micros_per_1k: 3000\n    output_micros_per_1k: 15000\n"
	cfg, err = loadYAML(t, ok)
	if err != nil || cfg.Metrics.MinSample != 30 || cfg.Metrics.FollowUpDays != 14 || cfg.Metrics.Timeout() != 10*time.Second || cfg.Metrics.Tariff == nil {
		t.Fatalf("%+v %v", cfg.Metrics, err)
	}
	for name, tc := range map[string]struct{ body, want string }{
		"negative sample":     {base + "metrics:\n  min_sample: -1\n", "min_sample"},
		"huge sample":         {base + "metrics:\n  min_sample: 1000000\n", "min_sample"},
		"follow-up too long":  {base + "metrics:\n  follow_up_days: 91\n", "follow_up_days"},
		"timeout too long":    {base + "metrics:\n  query_timeout: 5m\n", "query_timeout"},
		"timeout not a time":  {base + "metrics:\n  query_timeout: soon\n", "query_timeout"},
		"tariff no version":   {base + "metrics:\n  tariff: {currency: USD, input_micros_per_1k: 1}\n", "tariff.version"},
		"tariff bad currency": {base + "metrics:\n  tariff: {version: v1, currency: dollars}\n", "tariff.currency"},
		"tariff negative":     {base + "metrics:\n  tariff: {version: v1, currency: USD, input_micros_per_1k: -5}\n", "tariff prices"},
	} {
		if _, err := loadYAML(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
