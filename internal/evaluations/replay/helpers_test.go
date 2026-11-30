package replay

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func repoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
}

func shippedDataset(t testing.TB) Dataset {
	t.Helper()
	ds, err := LoadDataset(filepath.Join(repoRoot(t), "examples/banking/tests/execution-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// textReader returns a fixed bundle whatever the query, as a release does. It
// counts reads so a test can see what each arm read.
type textReader struct {
	k     Knowledge
	mu    sync.Mutex
	reads int
}

func (r *textReader) Context(context.Context, ContextQuery) (Knowledge, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return r.k, nil
}

func know(uri string, texts ...string) *textReader {
	k := Knowledge{Status: StatusOK}
	for i, t := range texts {
		k.Items = append(k.Items, KnowledgeItem{URI: uri, SectionID: "s0-" + strings.Repeat("a", 11) + string(rune('a'+i)), Title: "t", Text: t})
	}
	k.Citations = []Citation{{URI: uri, ReleaseSHA: strings.Repeat("a", 40)}}
	return &textReader{k: k}
}

func side(arm string, r KnowledgeReader) Side {
	return Side{Ref: ArmRef{Arm: arm, ReleaseID: arm + "-release", SHA: strings.Repeat("a", 40)}, Reader: r}
}

// stepClock advances by a fixed step on every call, so a latency is exact.
func stepClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(step)
		return now
	}
}

func request(ds Dataset, id string) ReplayRequest {
	return ReplayRequest{EvaluationID: id, DatasetDigest: ds.Digest(), BaselineReleaseID: "base", CandidateID: "cand"}
}

// corpusKnowledge is the text of a shipped pair of releases for one set of
// pages, read from disk and without front matter. It stands in for retrieval in
// tests that do not need a database.
func corpusKnowledge(t testing.TB, release string, pages ...string) *textReader {
	t.Helper()
	k := Knowledge{Status: StatusOK}
	root := filepath.Join(repoRoot(t), "examples/banking/tests/execution-corpus")
	for _, page := range pages {
		raw, err := os.ReadFile(filepath.Join(root, release, page)) // #nosec G304 -- test fixture
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if i := strings.Index(text[3:], "\n---"); strings.HasPrefix(text, "---") && i > 0 {
			text = text[3+i+4:]
		}
		uri := "kb://exec/" + strings.TrimSuffix(strings.TrimSuffix(page, "/SKILL.md"), ".md")
		k.Items = append(k.Items, KnowledgeItem{URI: uri, SectionID: "s0-000000000000", Title: page, Text: text})
		k.Citations = append(k.Citations, Citation{URI: uri, ReleaseSHA: strings.Repeat("a", 40)})
	}
	return &textReader{k: k}
}

var requiredRE = regexp.MustCompile(`required: \[(\w+)\]`)

// treeKnowledge is every page of a shipped release as one bundle: the pages
// common to both releases and the ones of the named release. There is no
// ranking, so it shows what the policies do with the text of a release, not
// what retrieval selects. The integration tests use real retrieval.
func treeKnowledge(t testing.TB, release string) *textReader {
	t.Helper()
	k := Knowledge{Status: StatusOK}
	root := filepath.Join(repoRoot(t), "examples/banking/tests/execution-corpus")
	for _, dir := range []string{"common", release} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") {
				return err
			}
			raw, err := os.ReadFile(path) // #nosec G304 G122 -- test fixture
			if err != nil {
				return err
			}
			text := string(raw)
			item := KnowledgeItem{SectionID: "s0-000000000000", Title: filepath.Base(path)}
			if i := strings.Index(text[3:], "\n---"); strings.HasPrefix(text, "---") && i > 0 {
				front := text[3 : 3+i]
				text = text[3+i+4:]
				if m := requiredRE.FindStringSubmatch(front); m != nil {
					item.Contract = &Contract{Tool: "kafka.consume", Params: map[string]string{m[1]: "string"}, Required: []string{m[1]}}
				}
			}
			item.Text = text
			rel, _ := filepath.Rel(filepath.Join(root, dir), path)
			item.URI = "kb://exec/" + strings.TrimSuffix(strings.TrimSuffix(filepath.ToSlash(rel), "/SKILL.md"), ".md")
			k.Items = append(k.Items, item)
			k.Citations = append(k.Citations, Citation{URI: item.URI, ReleaseSHA: strings.Repeat("a", 40)})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return &textReader{k: k}
}

func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}
