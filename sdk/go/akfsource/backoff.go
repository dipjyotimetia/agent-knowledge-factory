package akfsource

import "time"

// BackoffDelay is the wait before a retry of a transport failure. attempt
// starts at 1. The wait doubles from 100ms and never exceeds max. A
// non-positive max does not cap.
func BackoffDelay(attempt int, max time.Duration) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	shift := attempt
	if shift > 6 {
		shift = 6
	}
	d := time.Duration(1<<shift) * 100 * time.Millisecond
	if max > 0 && d > max {
		return max
	}
	return d
}

// CapWait bounds a provider Retry-After. A non-positive wait becomes zero.
// A wait above max becomes max. A non-positive max does not cap.
func CapWait(wait, max time.Duration) time.Duration {
	if wait < 0 {
		wait = 0
	}
	if max > 0 && wait > max {
		return max
	}
	return wait
}

// ClampPage bounds a page size. A non-positive limit becomes def. A limit
// above max becomes max. A non-positive max does not cap.
func ClampPage(limit, def, max int) int {
	switch {
	case limit <= 0:
		return def
	case max > 0 && limit > max:
		return max
	default:
		return limit
	}
}
