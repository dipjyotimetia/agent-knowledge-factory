package learning

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Format names an output format.
const (
	FormatJSON     = "json"
	FormatMarkdown = "markdown"
)

// JSON renders the report as indented JSON. The encoding is deterministic: the
// same report always gives the same bytes.
func JSON(r Report) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Render renders the report in a named format.
func Render(r Report, format string) ([]byte, error) {
	switch format {
	case FormatJSON, "":
		return JSON(r)
	case FormatMarkdown, "md":
		return []byte(Markdown(r)), nil
	}
	return nil, fmt.Errorf("unknown format")
}

// Num formats a value the way the JSON encoder does, and null as null. The
// Markdown report uses it for every figure so the two formats agree exactly.
func Num(v *float64) string {
	if v == nil {
		return "null"
	}
	b, _ := json.Marshal(*v)
	return string(b)
}

// Int formats an integer, and null as null.
func Int(v *int64) string {
	if v == nil {
		return "null"
	}
	return strconv.FormatInt(*v, 10)
}

// CohortLabel is the stable text of a replay cohort, or a dash.
func CohortLabel(c map[string]string) string {
	if len(c) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := c[k]
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, " ")
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func strOrNone(s *string) string {
	if s == nil {
		return "none"
	}
	return *s
}

// Markdown renders the report. Every figure is printed with Num and Int, so it
// is the same text the JSON holds.
func Markdown(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Learning effectiveness report\n\n")
	fmt.Fprintf(&b, "- schema_version: %d (registry %d)\n- workspace: %s\n- range: [from,to) = [%s, %s) UTC, %s days\n- as_of: %s\n",
		r.SchemaVersion, r.RegistryVersion, r.Workspace, ts(r.Range.From), ts(r.Range.To), strconv.FormatFloat(r.Range.Days, 'f', -1, 64), ts(r.AsOf))
	fmt.Fprintf(&b, "- filters: task_kind=%s release=%s breakdown=%s\n", strOrNone(r.Filters.TaskKind), strOrNone(r.Filters.Release), strOrNone(r.Filters.Breakdown))
	fmt.Fprintf(&b, "- active_revision: %s generation %d, config_digest %s\n", strOrNone(r.Versions.ActiveRevision), r.Versions.Generation, r.Versions.ConfigDigest)
	if r.Versions.TariffVersion != nil {
		fmt.Fprintf(&b, "- tariff: %s (%s)\n", *r.Versions.TariffVersion, strOrNone(r.Versions.TariffCurrency))
	}
	fmt.Fprintf(&b, "- query budget: %d of %d queries, %d ms statement timeout\n\n", r.Budget.Queries, r.Budget.MaxQueries, r.Budget.StatementTimeoutMS)

	fmt.Fprintf(&b, "## Reading rules\n\n")
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "- %s\n", n)
	}

	c := r.Completeness
	fmt.Fprintf(&b, "\n## Data completeness\n\n")
	fmt.Fprintf(&b, "- completed runs: %d, known outcome: %d, independent outcome: %d, with revision: %d, with task kind: %d\n",
		c.Runs.Completed, c.Runs.KnownOutcome, c.Runs.IndependentOutcome, c.Runs.WithRevision, c.Runs.WithTaskKind)
	fmt.Fprintf(&b, "- known outcome coverage: %s, independent outcome coverage: %s, revision coverage: %s\n",
		Num(c.Runs.KnownOutcomeCoverage), Num(c.Runs.IndependentCoverage), Num(c.Runs.RevisionCoverage))
	fmt.Fprintf(&b, "- excluded completion conflicts: %d, late arrivals excluded: %d\n", c.Runs.ExcludedConflict, c.Runs.LateArrivalsExcluded)
	fmt.Fprintf(&b, "- retrieval events observed: %d, window retained: %t\n", c.Retrieval.ObservedEvents, c.Retrieval.WindowRetained)
	fmt.Fprintf(&b, "- retention: %d days, floor %s, window starts before floor: %t\n", c.Retention.Days, ts(c.Retention.Floor), c.Retention.WindowStartsBeforeFloor)
	fmt.Fprintf(&b, "- replay: %d finished comparisons, %d pairs observed, pairs missing %s, cohorts truncated %t\n",
		c.Replay.Comparisons, c.Replay.PairsObserved, Int(c.Replay.PairsMissing), c.Replay.CohortsTruncated)

	fmt.Fprintf(&b, "\n## Metrics\n\n| id | cohort | evidence | value | unit | numerator | denominator | sample_size | status | reason |\n|---|---|---|---|---|---|---|---|---|---|\n")
	for _, m := range r.Metrics {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s | %d | %s | %s |\n", m.ID, CohortLabel(m.Cohort), m.Evidence, Num(m.Value), m.Unit,
			Int(m.Numerator), Int(m.Denominator), m.SampleSize, m.Status, orDash(m.Reason))
	}
	for _, m := range r.Metrics {
		if len(m.Details) == 0 && m.Breakdown == nil && len(m.Caveats) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n### %s %s\n\n", m.ID, CohortLabel(m.Cohort))
		for _, d := range m.Details {
			fmt.Fprintf(&b, "- %s: %s %s", d.Name, Num(d.Value), d.Unit)
			if d.Numerator != nil || d.Denominator != nil {
				fmt.Fprintf(&b, " (%s / %s)", Int(d.Numerator), Int(d.Denominator))
			}
			if d.Note != "" {
				fmt.Fprintf(&b, " - %s", d.Note)
			}
			b.WriteString("\n")
		}
		if bd := m.Breakdown; bd != nil {
			fmt.Fprintf(&b, "- breakdown by %s (groups under %d are suppressed, %d suppressed):\n", bd.By, bd.MinGroup, bd.SuppressedGroups)
			for _, g := range bd.Groups {
				fmt.Fprintf(&b, "  - %s: %s (%d / %d) %s\n", g.Key, Num(g.Value), g.Numerator, g.Denominator, g.Status)
			}
		}
		for _, cv := range m.Caveats {
			fmt.Fprintf(&b, "- caveat: %s\n", cv)
		}
	}
	fmt.Fprintf(&b, "\n## Definitions\n\n")
	for _, d := range r.Definitions {
		fmt.Fprintf(&b, "### %s (v%d, owner %s)\n\n- formula: %s\n- cohort: %s\n- sources: %s\n- filters: %s\n", d.ID, d.Version, d.Owner, d.Formula, d.Cohort,
			strings.Join(d.Sources, "; "), orDash(strings.Join(d.Filters, ", ")))
		for _, cv := range d.Caveats {
			fmt.Fprintf(&b, "- caveat: %s\n", cv)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
