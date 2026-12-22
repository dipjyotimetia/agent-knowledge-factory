package governance_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// A data-access contract makes claims that quote no text, so they have no
// source span. The scan stores them like any other claim: a release that
// holds one contract page still has its conflicts recorded.
func TestScanRecordsConflictsOfAReleaseWithADataAccessContract(t *testing.T) {
	contract, err := os.ReadFile(filepath.Join("..", "..", "examples", "banking", "tests", "retrieval-corpus", "events", "movement-query.md"))
	if err != nil {
		t.Fatal(err)
	}
	// The rig's clock is earlier than the fixture's review date, and the rig
	// registers its own source.
	contract = regexp.MustCompile(`last_reviewed: .*`).ReplaceAll(contract, []byte("last_reviewed: 2026-01-01"))
	contract = regexp.MustCompile(`resource: .*`).ReplaceAll(contract, []byte("resource: "+contractDoc))
	r := newRig(t, testPolicy(t))
	entity := owned + "x-akf-entity: payment-events\n"
	r.install(map[string]string{
		"query.md": string(contract),
		"a.md":     note("Consumer notes", entity, "Consumers must deduplicate by `eventId`."),
		"b.md":     note("Replay notes", entity, "The loader must deduplicate by `movementId`."),
	})
	res, err := r.store().Scan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Opened != 1 {
		t.Fatalf("scan %+v", res)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_claims WHERE workspace_id=$1 AND origin='contract' AND source_span_ids='{}'`); n == 0 {
		t.Fatal("the contract's claims were not stored")
	}
}
