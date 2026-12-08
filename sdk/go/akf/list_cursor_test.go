package akf_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
)

// A tampered list cursor or an over-limit page is a 400 invalid_request on
// both transports, never a server error.
func TestListRejectsTamperedCursors(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	ctx := context.Background()
	for _, kind := range kinds {
		c := r.client(kind, r.wsA, func(o *akf.Options) { o.MaxRetries = -1 })
		for _, req := range []akf.ListRequest{{Cursor: "\x00"}, {Cursor: "kb://x/\x01"}, {Cursor: "not-a-uri"}, {Limit: 65}} {
			_, err := c.List(ctx, req)
			var apiErr *akf.Error
			if !errors.As(err, &apiErr) || !errors.Is(err, akf.ErrInvalidRequest) || apiErr.Status != 400 {
				t.Fatalf("%s %q limit %d: %v", kind, req.Cursor, req.Limit, err)
			}
		}
		if page, err := c.List(ctx, akf.ListRequest{Limit: 64}); err != nil || len(page.Items) == 0 {
			t.Fatalf("%s limit 64: %v", kind, err)
		}
	}
}
