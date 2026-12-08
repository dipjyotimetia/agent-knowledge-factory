package akfsource

import "time"

// BackoffDelay is the wait before a retry of a transport failure. attempt
// starts at 1. The wait doubles from 100ms and never exceeds ceiling. A
// non-positive ceiling does not cap.
func BackoffDelay(attempt int, ceiling time.Duration) time.Duration {
	shift := min(max(attempt, 0), 6)
	d := time.Duration(1<<shift) * 100 * time.Millisecond
	if ceiling > 0 && d > ceiling {
		return ceiling
	}
	return d
}

// CapWait bounds a provider Retry-After. A non-positive wait becomes zero.
// A wait above ceiling becomes ceiling. A non-positive ceiling does not cap.
func CapWait(wait, ceiling time.Duration) time.Duration {
	wait = max(wait, 0)
	if ceiling > 0 && wait > ceiling {
		return ceiling
	}
	return wait
}

// ClampPage bounds a page size. A non-positive limit becomes def. A limit
// above ceiling becomes ceiling. A non-positive ceiling does not cap.
func ClampPage(limit, def, ceiling int) int {
	switch {
	case limit <= 0:
		return def
	case ceiling > 0 && limit > ceiling:
		return ceiling
	default:
		return limit
	}
}
