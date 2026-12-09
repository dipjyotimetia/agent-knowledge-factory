package akfsource

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCheckpointAdvancesOnlyAfterCommit(t *testing.T) {
	cp := Checkpoint{Cursor: "page-0"}
	page := ChangePage{Next: "page-1", Head: "abc", More: true}
	if got := cp.Advance(page, false); got != "page-0" || cp.Cursor != "page-0" {
		t.Fatalf("uncommitted cursor = %q", got)
	}
	if got := cp.Advance(page, true); got != "page-1" || cp.Head != "abc" {
		t.Fatalf("committed cursor = %+v", cp)
	}
}

func TestSecretRefRejectsLiterals(t *testing.T) {
	got, err := ParseSecretRef("env:GITHUB_READONLY_TOKEN")
	if err != nil || got.Kind != SecretEnv || EnvKey(got) != "GITHUB_READONLY_TOKEN" {
		t.Fatalf("env ref: %+v %v", got, err)
	}
	got, err = ParseSecretRef("oauth:sharepoint")
	if err != nil || EnvKey(got) != "AKF_OAUTH_sharepoint" {
		t.Fatalf("oauth ref: %+v %v", got, err)
	}
	for _, bad := range []string{"", "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "env:", "file:/tmp/key", "env:has-dash"} {
		if _, err := ParseSecretRef(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestNormalizeTagsDropsNamesAndCaps(t *testing.T) {
	got := NormalizeTags([]string{"User:AbC", "user:abc", "Ada Lovelace", "group:finance"})
	if strings.Join(got, ",") != "group:finance,user:abc" {
		t.Fatalf("tags = %v", got)
	}
	if err := ValidateCallerTags([]string{"user:abc"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateCallerTags([]string{TagACLUnknown}); err == nil {
		t.Fatal("a caller was granted the fail-closed tag")
	}
	wide := make([]string, 0, MaxAuthzTags+1)
	for i := range MaxAuthzTags + 1 {
		wide = append(wide, "g"+itoa(i))
	}
	if got := NormalizeTags(wide); len(got) != 1 || got[0] != TagACLUnknown {
		t.Fatalf("over-cap tags = %v", got)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestAllowlistMatchesHostPortAndPath(t *testing.T) {
	a := Allowlist{Hosts: []string{"graph.microsoft.com", "127.0.0.1:9"}, PathPrefixes: []string{"/v1.0/"}}
	if !a.AllowsHost("graph.microsoft.com", "443", "https") || a.AllowsHost("graph.microsoft.com", "8443", "https") {
		t.Fatal("default port")
	}
	if !a.AllowsHost("127.0.0.1", "9", "http") || a.AllowsHost("127.0.0.1", "80", "http") {
		t.Fatal("explicit port")
	}
	if !a.AllowsPath("/v1.0/sites") || a.AllowsPath("/v1/sites") {
		t.Fatal("path")
	}
}

func TestBackoffMatchesTransport(t *testing.T) {
	if BackoffDelay(1, 5*time.Second) != 200*time.Millisecond {
		t.Fatalf("attempt 1 = %s", BackoffDelay(1, 5*time.Second))
	}
	if CapWait(9*time.Second, 5*time.Second) != 5*time.Second || CapWait(-1, time.Second) != 0 {
		t.Fatal("cap")
	}
	if ClampPage(0, 100, 500) != 100 || ClampPage(900, 100, 500) != 500 || ClampPage(40, 100, 500) != 40 {
		t.Fatal("page")
	}
}

func TestEvidencePinRequiresIdentity(t *testing.T) {
	ok := Snapshot{SourceID: "kb", Location: "github://o/r/docs/a.md", Version: strings.Repeat("a", 40), Digest: "sha256:" + strings.Repeat("ab", 32)}
	pin, err := EvidencePin(ok)
	if err != nil || pin.Version != ok.Version {
		t.Fatal(err)
	}
	ok.Digest = "nope"
	if _, err := EvidencePin(ok); !errors.Is(err, ErrUnpinned) {
		t.Fatal(err)
	}
}

type scripted struct {
	pages []ChangePage
	body  []byte
}

func (s *scripted) Discover(_ context.Context, _ Scope, cursor Cursor, limit int) (ChangePage, error) {
	if limit <= 0 {
		return ChangePage{}, errors.New("limit")
	}
	for i, page := range s.pages {
		if cursor == "" && i == 0 {
			return page, nil
		}
		if i > 0 && s.pages[i-1].Next == cursor {
			return page, nil
		}
	}
	return ChangePage{}, ErrNotFound
}

func (s *scripted) Fetch(_ context.Context, ref ImmutableSourceRef) (Snapshot, error) {
	if !strings.HasPrefix(ref.Location, "fixture://") {
		return Snapshot{}, ErrNotAllowlisted
	}
	return Snapshot{SourceID: ref.SourceID, Location: ref.Location, Version: ref.Version, Content: s.body, Digest: "sha256:" + strings.Repeat("cd", 32), Permission: PermissionState{Status: PermissionGranted, Proof: ProofProvider, AuthzTags: []string{"group:finance"}}}, nil
}

func (s *scripted) Metadata(_ context.Context, ref SourceRef) (Metadata, error) {
	return Metadata{Location: ref.Location, Version: "v1"}, nil
}

func (s *scripted) Permissions(_ context.Context, ref SourceRef) (PermissionState, error) {
	if ref.Location == "" {
		return PermissionState{}, ErrNotAllowlisted
	}
	return PermissionState{Status: PermissionGranted, Proof: ProofProvider, Code: "ok"}, nil
}

// TestHarness is the connector conformance fixture. A provider author can
// point the same assertions at a real connector backed by httptest.
func TestHarness(t *testing.T) {
	conn := &scripted{
		body: []byte("the daily limit is 500\n"),
		pages: []ChangePage{
			{Changes: []Change{{SourceID: "wiki", Location: "fixture://page", Version: "etag-1", Kind: ChangeUpsert}}, Next: "c1", More: true, ListsAll: false},
			{Changes: []Change{{SourceID: "wiki", Location: "fixture://gone", Version: "etag-0", Kind: ChangeDelete}}, Next: "c2", More: false, Full: true, ListsAll: false},
		},
	}
	var _ Connector = conn
	cp := Checkpoint{}
	page, err := conn.Discover(context.Background(), Scope{SourceID: "wiki"}, cp.Cursor, ClampPage(0, 50, 100))
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Kind != ChangeUpsert {
		t.Fatal(err)
	}
	if cp.Advance(page, false) != "" {
		t.Fatal("cursor moved before commit")
	}
	snap, err := conn.Fetch(context.Background(), ImmutableSourceRef{SourceID: "wiki", Location: page.Changes[0].Location, Version: page.Changes[0].Version})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EvidencePin(snap); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Fetch(context.Background(), ImmutableSourceRef{Location: "https://evil.example/x", Version: "1"}); !errors.Is(err, ErrNotAllowlisted) {
		t.Fatalf("outside allowlist: %v", err)
	}
	if cp.Advance(page, true) != "c1" {
		t.Fatal("cursor did not advance after commit")
	}
	next, err := conn.Discover(context.Background(), Scope{SourceID: "wiki"}, cp.Cursor, 50)
	if err != nil || len(next.Changes) != 1 || next.Changes[0].Kind != ChangeDelete || next.ListsAll {
		t.Fatalf("delete page: %+v %v", next, err)
	}
	state, err := conn.Permissions(context.Background(), SourceRef{SourceID: "wiki", Location: "fixture://page"})
	if err != nil || state.Status != PermissionGranted {
		t.Fatal(err)
	}
}

func TestRegistryBuildsTheRegisteredProvider(t *testing.T) {
	if err := Register("fixture", func(cfg HostConfig) (Connector, error) {
		if cfg.Token == "" {
			return nil, errors.New("missing token")
		}
		return &scripted{body: []byte(cfg.Token)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		regMu.Lock()
		delete(builders, "fixture")
		regMu.Unlock()
	})
	conn, err := Build("fixture", HostConfig{Token: "resolved-secret"})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := conn.Fetch(context.Background(), ImmutableSourceRef{SourceID: "s", Location: "fixture://a", Version: "1"})
	if err != nil || string(snap.Content) != "resolved-secret" {
		t.Fatalf("build: %v %q", err, snap.Content)
	}
	if _, err := Build("no-such", HostConfig{}); err == nil || !Registered("fixture") || Registered("no-such") {
		t.Fatal("registry lookup")
	}
}

// A root matches only at the start of a location's object part, after the
// provider prefix, never somewhere inside another container's path.
func TestAllowlistRootIsAnchoredToTheProviderPrefix(t *testing.T) {
	cases := []struct {
		roots    []string
		location string
		want     bool
	}{
		{[]string{"docs/a.md"}, "github://o/r/docs/a.md", true},
		{[]string{"docs/a.md"}, "github://o/r/docs/a.md/x", true},
		{[]string{"docs/"}, "github://o/r/docs/b.md", true},
		{[]string{"page-1"}, "notion://page-1", true},
		{[]string{"drive-1"}, "sharepoint://drives/drive-1/items/i1", true},
		{[]string{"site-1"}, "sharepoint://sites/site-1/pages/p1", true},
		{[]string{"github://o/r/docs/"}, "github://o/r/docs/a.md", true},
		{[]string{"docs/a.md"}, "docs/a.md", true},
		// Negative: the root appears inside another path, or in a container
		// segment, or only as a suffix.
		{[]string{"docs/a.md"}, "github://other/repo/x/docs/a.md", false},
		{[]string{"docs/a.md"}, "github://o/r/x/docs/a.md/y", false},
		{[]string{"repo"}, "github://other/repo/docs/a.md", false},
		{[]string{"docs/a.md"}, "github://o/r/docs/a.md.bak", false},
		{[]string{"page-1"}, "notion://evil/page-1", false},
		{[]string{"page-1"}, "notion://page-10", false},
		{[]string{"drive-1"}, "sharepoint://drives/drive-2/items/drive-1", false},
		{[]string{"drive-1"}, "sharepoint://drives", false},
		{[]string{"github://o/r/docs/"}, "github://other/r/docs/a.md", false},
		{[]string{"docs/"}, "x/docs/a.md", false},
	}
	for _, tc := range cases {
		if got := (Allowlist{Roots: tc.roots}).AllowsRoot(tc.location); got != tc.want {
			t.Errorf("roots %v, location %q: got %v, want %v", tc.roots, tc.location, got, tc.want)
		}
	}
	if !(Allowlist{}).AllowsRoot("anything://x") {
		t.Fatal("an empty root list allows every location")
	}
}
