package learning

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

// UnknownTaskKind is the bucket of runs and gaps that carry no task kind. A
// filter of this value selects exactly those rows.
const UnknownTaskKind = "unknown"

var releasePattern = regexp.MustCompile(`^(unknown|[0-9a-f]{7,64})$`)

// Params is a validated request. Build one with ParseParams.
type Params struct {
	From, To  time.Time
	TaskKind  string
	Release   string
	Breakdown string
	// AsOf is the received-time cutoff and the report time. Zero means now. The
	// HTTP route and the CLI never set it: it exists so a caller that holds a
	// clock (tests, the banking showcase) recomputes a report exactly.
	AsOf time.Time
}

func invalid(code, message string) error { return &InvalidError{Code: code, Message: message} }

// ParseParams validates a request. from and to are RFC 3339 timestamps of any
// offset and are normalised to UTC. With neither given the window is the last
// 30 days before now. With only from, the window is 30 days from it. With only
// to, the window is the 30 days before it. The window is [from, to), must be
// positive and at most 90 days. taskKind is matched exactly. release is an
// exact recorded run revision (a lower-case commit SHA) or "unknown".
func ParseParams(from, to, taskKind, release, breakdown string, now time.Time) (Params, error) {
	now = now.UTC()
	p := Params{TaskKind: taskKind, Release: release, Breakdown: breakdown}
	var err error
	if from != "" {
		if p.From, err = parseTime(from); err != nil {
			return Params{}, invalid("invalid_range", "from must be an RFC 3339 timestamp")
		}
	}
	if to != "" {
		if p.To, err = parseTime(to); err != nil {
			return Params{}, invalid("invalid_range", "to must be an RFC 3339 timestamp")
		}
	}
	switch {
	case from == "" && to == "":
		p.To = now
		p.From = now.Add(-DefaultRange)
	case from == "":
		p.From = p.To.Add(-DefaultRange)
	case to == "":
		p.To = p.From.Add(DefaultRange)
	}
	if !p.To.After(p.From) {
		return Params{}, invalid("invalid_range", "to must be after from")
	}
	if p.To.Sub(p.From) > MaxRange {
		return Params{}, invalid("range_too_large", "the range must be at most 90 days")
	}
	if err := validateFilters(p.TaskKind, p.Release, p.Breakdown); err != nil {
		return Params{}, err
	}
	return p, nil
}

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func validateFilters(taskKind, release, breakdown string) error {
	if taskKind != "" {
		if len(taskKind) > 128 || strings.IndexFunc(taskKind, func(r rune) bool { return unicode.IsControl(r) || r == 0xFFFD }) >= 0 {
			return invalid("invalid_filter", "task_kind must be 1 to 128 printable characters")
		}
	}
	if release != "" && !releasePattern.MatchString(release) {
		return invalid("invalid_filter", "release must be a lower-case commit SHA of 7 to 64 hex digits, or unknown")
	}
	switch breakdown {
	case "", ByTaskKind, ByRelease:
	default:
		return invalid("invalid_filter", "breakdown must be task_kind or release")
	}
	return nil
}
