package retrieval_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// zeroGolden is the context bundles of every benchmark case and the ranking
// digests, as the engine produced them before graph expansion existed (ADR
// 0024 step 4). It was regenerated for kf34-sections-v3, which moves only the
// version string in these bundles: with the v2 string they are byte-identical.
// Regenerate it only for a deliberate ranking change:
//
//	AKF_UPDATE_GOLDEN=1 go test ./internal/retrieval -run '^TestGraphOffIsByteIdentical$' -count=1
const zeroGolden = "testdata/graph-zero-golden.json"

type golden struct {
	Digests map[string]string `json:"digests"`
	Bundles map[string]string `json:"bundles"`
}

// zeroConfigs are the configurations whose identity must not move: the
// default and every non-lexical mode, each with graph expansion at zero.
func zeroConfigs() map[string]retrieval.Config {
	out := map[string]retrieval.Config{}
	for _, m := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections, retrieval.ModeVector, retrieval.ModeHybridRRF} {
		cfg := retrieval.DefaultConfig()
		cfg.Mode = m
		out[string(m)] = cfg
	}
	return out
}

// With graph expansion at its zero value, every context bundle of
// retrieval-cases.json and every Config.Digest is byte-identical to what the
// engine produced before expansion existed. Release identifiers, which are
// random per run, are replaced after the bundle is serialised; their length
// is fixed, so the budget arithmetic is unchanged.
func TestGraphOffIsByteIdentical(t *testing.T) {
	b, corpus := benchDataset(t)
	r, releaseID, sha := benchRig(t, b, corpus)
	got := golden{Digests: map[string]string{}, Bundles: map[string]string{}}
	for name, cfg := range zeroConfigs() {
		got.Digests[name] = cfg.Digest()
	}
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	svc := r.reader(cfg)
	e := retrieval.Engine{Config: cfg}
	src := retrieval.PublishedSource(svc, r.ws)
	for _, c := range b.Cases {
		var types []string
		if c.Type != "" {
			types = []string{c.Type}
		}
		bundle, err := e.Context(t.Context(), src, retrieval.ContextRequest{Query: c.Query, Types: types, Domain: c.Domain})
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		raw, err := json.Marshal(bundle)
		if err != nil {
			t.Fatal(err)
		}
		norm := strings.NewReplacer(releaseID, "<release-id>", sha, "<release-sha>").Replace(string(raw))
		sum := sha256.Sum256([]byte(norm))
		got.Bundles[c.ID] = hex.EncodeToString(sum[:])
	}
	path := filepath.Join("testdata", filepath.Base(zeroGolden))
	if os.Getenv("AKF_UPDATE_GOLDEN") == "1" {
		raw, err := json.MarshalIndent(got, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want golden
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	for name, d := range want.Digests {
		if got.Digests[name] != d {
			t.Errorf("Config.Digest of %s moved: %s, want %s", name, got.Digests[name], d)
		}
	}
	if len(want.Bundles) != len(got.Bundles) {
		t.Errorf("golden has %d bundles, the dataset %d cases: regenerate it with the engine before the change", len(want.Bundles), len(got.Bundles))
	}
	for id, d := range want.Bundles {
		if got.Bundles[id] != d {
			t.Errorf("bundle of %s changed with graph expansion off", id)
		}
	}
}
