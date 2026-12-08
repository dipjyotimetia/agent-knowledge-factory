package sources_test

import (
	"net/http"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// A path that is not a readable file at the scanned commit (a symlink, a
// submodule, a file too large for the contents API) is rejected and the scan
// completes; it used to fail the page on every run. A plain 403 on one file
// stops the source without moving the checkpoint; it used to be skipped as
// vanished while an incremental scan moved past the change for good.
func TestFetchErrorsRejectDeterministicAndHoldOnForbidden(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(21), sha(22)
	f.commit(a, map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	if res := mustSync(t, s, "kb"); res.Outcome != "complete" {
		t.Fatalf("first scan: %+v", res)
	}
	f.commit(b, map[string]string{
		"docs/a.md":      "alpha two\n",
		"docs/link.md":   "target",
		"docs/sub":       "submodule",
		"docs/large.md":  "large",
		"docs/denied.md": "guarded\n",
	})
	f.contents["docs/link.md"] = rawResponse{http.StatusOK, `{"type":"symlink","target":"../x"}`}
	f.contents["docs/sub"] = rawResponse{http.StatusOK, `{"type":"submodule"}`}
	f.contents["docs/large.md"] = rawResponse{http.StatusOK, `{"type":"file","encoding":"none","content":"","size":500}`}
	f.contents["docs/denied.md"] = rawResponse{http.StatusForbidden, `{"message":"Resource not accessible by integration"}`}
	f.point("main", b)

	res := mustSync(t, s, "kb")
	if res.Outcome == "complete" || res.Code != "unauthorized" {
		t.Fatalf("403 did not stop the source: %+v", res)
	}
	for _, c := range r.changes("kb") {
		if c.Location == loc+"docs/denied.md" {
			t.Fatalf("403 was recorded as a change: %+v", c)
		}
	}

	delete(f.contents, "docs/denied.md")
	res = mustSync(t, s, "kb")
	if res.Outcome != "complete" || res.Rejected != 3 {
		t.Fatalf("after the 403 cleared: %+v", res)
	}
	if got := r.snapshots(loc + "docs/denied.md"); len(got) != 1 {
		t.Fatalf("the change behind the 403 was lost: %+v", got)
	}
	rejected := map[string]bool{}
	for _, c := range r.changes("kb") {
		if c.State == "rejected" {
			rejected[c.Location] = c.Reject == "content-policy"
		}
	}
	for _, p := range []string{"docs/link.md", "docs/sub", "docs/large.md"} {
		if !rejected[loc+p] {
			t.Fatalf("%s not rejected: %v", p, rejected)
		}
	}
}
