package index_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
)

// stale_after is decided when the item is read, with the service clock. An
// item whose date passes after it was indexed is reported stale without a new
// release.
func TestStaleIsDecidedAtReadTime(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.md", "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://stale\n---\n\n# Stale\n")
	write("dated.md", "---\ntype: Note\ntitle: Dated\nstatus: stable\nstale_after: \"2030-01-01T00:00:00Z\"\n---\n\nSTALE_AT_READ_MARKER text.\n")
	write("broken.md", "---\ntype: Note\ntitle: Broken\nstatus: stable\nstale_after: \"not-a-date\"\n---\n\nSTALE_AT_READ_MARKER broken.\n")
	reset(t, "stale-read")
	mustWorkspace(t, admin, postgres.Workspace{ID: "stale-read", DisplayName: "Stale", KnowledgeRepo: "stale", KnowledgeRoot: dir})

	clock := time.Date(2029, 6, 1, 0, 0, 0, 0, time.UTC)
	svc := index.NewFixture(app)
	svc.Now = func() time.Time { return clock }
	if err := svc.Reindex(ctx, "stale-read", "stale-sha", dir); err != nil {
		t.Fatal(err)
	}
	check := func(uri string, want bool) {
		t.Helper()
		item, err := svc.Get(ctx, "stale-read", uri, "")
		if err != nil {
			t.Fatal(err)
		}
		if item.Stale != want || slices.Contains(item.Warnings, "stale") != want {
			t.Fatalf("%s at %s: stale=%v warnings=%v, want %v", uri, clock, item.Stale, item.Warnings, want)
		}
		hits, err := svc.Search(ctx, "stale-read", "STALE_AT_READ_MARKER", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hits {
			if h.URI == uri && (h.Stale != want || slices.Contains(h.Warnings, "stale") != want) {
				t.Fatalf("search %s at %s: stale=%v warnings=%v, want %v", uri, clock, h.Stale, h.Warnings, want)
			}
		}
	}
	check("kb://stale/dated", false)
	check("kb://stale/broken", true)
	clock = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	check("kb://stale/dated", true)
	check("kb://stale/broken", true)
}
