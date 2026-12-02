package akfsource

// Checkpoint is the server-side rule for a sync cursor. Advance moves it to
// the page's Next only when the caller has committed that page's effects.
// A false commit leaves the previous cursor in place, so a crash between
// fetch and commit retries the same page.
type Checkpoint struct {
	Cursor Cursor
	Head   string
}

// Advance records page when committed is true. The returned cursor is the
// one that may be stored.
func (c *Checkpoint) Advance(page ChangePage, committed bool) Cursor {
	if c == nil || !committed {
		if c == nil {
			return ""
		}
		return c.Cursor
	}
	c.Cursor = page.Next
	if page.Head != "" {
		c.Head = page.Head
	}
	return c.Cursor
}
