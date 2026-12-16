package config

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Metrics configures the learning metrics learning effectiveness report. The report is
// read-only and computed on demand, so nothing here turns a feature on: every
// value only tightens or labels what the report says. Zero values select the
// documented defaults.
type Metrics struct {
	// MinSample is the smallest cohort of runs, gaps, proposals or retrieval
	// events from which a rate may be read as a trend. Smaller cohorts still show
	// their value and counts, with the status insufficient-data.
	MinSample int `yaml:"min_sample"`
	// MinReplayPairs is the same threshold for the eligible case-trial pairs of
	// a controlled replay cohort.
	MinReplayPairs int `yaml:"min_replay_pairs"`
	// FollowUpDays is the fixed follow-up window of the knowledge recurrence
	// measure.
	FollowUpDays int `yaml:"follow_up_days"`
	// SuppressBreakdownBelow hides a breakdown group whose denominator is
	// smaller, because a very small cohort can identify a single run or actor.
	SuppressBreakdownBelow int `yaml:"suppress_breakdown_below"`
	// QueryTimeout bounds every statement of one report.
	QueryTimeout string `yaml:"query_timeout"`
	// Tariff prices known model token usage. Without one, cost is unknown and the
	// report says so: the factory ships no price list.
	Tariff *MetricsTariff `yaml:"tariff"`
}

// MetricsTariff is an operator-stated price. Version and Currency are echoed
// in the report so a cost is never read without the tariff it used.
type MetricsTariff struct {
	Version  string `yaml:"version"`
	Currency string `yaml:"currency"`
	// InputMicrosPer1K and OutputMicrosPer1K are millionths of Currency per
	// thousand tokens.
	InputMicrosPer1K  int64 `yaml:"input_micros_per_1k"`
	OutputMicrosPer1K int64 `yaml:"output_micros_per_1k"`
}

// Metrics defaults and ceilings.
const (
	MetricsDefaultMinSample      = 20
	MetricsDefaultMinPairs       = 10
	MetricsDefaultFollowUpDays   = 30
	MetricsDefaultSuppressBelow  = 5
	MetricsDefaultQueryTimeout   = 5 * time.Second
	MetricsMaxQueryTimeout       = 30 * time.Second
	MetricsMaxFollowUpDays       = 90
	metricsMaxSampleSetting      = 100000
	metricsMaxTariffMicros       = 1_000_000_000
	metricsTariffVersionMaxBytes = 64
)

var (
	tariffVersionPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	tariffCurrencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

// Validate checks the settings.
func (m Metrics) Validate() error {
	for name, v := range map[string]int{"min_sample": m.MinSample, "min_replay_pairs": m.MinReplayPairs, "suppress_breakdown_below": m.SuppressBreakdownBelow} {
		if v < 0 || v > metricsMaxSampleSetting {
			return fmt.Errorf("metrics %s must be between 0 and %d", name, metricsMaxSampleSetting)
		}
	}
	if m.FollowUpDays < 0 || m.FollowUpDays > MetricsMaxFollowUpDays {
		return fmt.Errorf("metrics follow_up_days must be between 1 and %d", MetricsMaxFollowUpDays)
	}
	if m.QueryTimeout != "" {
		d, err := time.ParseDuration(m.QueryTimeout)
		if err != nil || d < time.Second || d > MetricsMaxQueryTimeout {
			return fmt.Errorf("metrics query_timeout must be a duration from 1s to %s", MetricsMaxQueryTimeout)
		}
	}
	if t := m.Tariff; t != nil {
		switch {
		case !tariffVersionPattern.MatchString(t.Version) || len(t.Version) > metricsTariffVersionMaxBytes:
			return errors.New("metrics tariff.version is required: letters, digits, dot, underscore or dash")
		case !tariffCurrencyPattern.MatchString(t.Currency):
			return errors.New("metrics tariff.currency must be a three letter code such as USD")
		case t.InputMicrosPer1K < 0 || t.OutputMicrosPer1K < 0 || t.InputMicrosPer1K > metricsMaxTariffMicros || t.OutputMicrosPer1K > metricsMaxTariffMicros:
			return errors.New("metrics tariff prices must be between 0 and 1000000000 micros per 1k tokens")
		}
	}
	return nil
}

// Resolved returns the settings with defaults applied.
func (m Metrics) Resolved() Metrics {
	if m.MinSample == 0 {
		m.MinSample = MetricsDefaultMinSample
	}
	if m.MinReplayPairs == 0 {
		m.MinReplayPairs = MetricsDefaultMinPairs
	}
	if m.FollowUpDays == 0 {
		m.FollowUpDays = MetricsDefaultFollowUpDays
	}
	if m.SuppressBreakdownBelow == 0 {
		m.SuppressBreakdownBelow = MetricsDefaultSuppressBelow
	}
	if m.QueryTimeout == "" {
		m.QueryTimeout = MetricsDefaultQueryTimeout.String()
	}
	return m
}

// Timeout is the per-statement bound.
func (m Metrics) Timeout() time.Duration {
	d, err := time.ParseDuration(m.QueryTimeout)
	if err != nil || d <= 0 {
		return MetricsDefaultQueryTimeout
	}
	return d
}
