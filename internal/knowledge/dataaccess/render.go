package dataaccess

import (
	"bytes"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/frontmatter"
	"go.yaml.in/yaml/v3"
)

// PagePath is the stable path of a contract in the knowledge repository. It
// derives from the contract's own identity, so two contracts never share a
// file and an update finds the same file.
func PagePath(c Contract) string { return "data-access/" + c.Domain + "/" + c.ID + ".md" }

// PageSource is one OKF sources entry of a rendered page.
type PageSource struct {
	ID       string `yaml:"id"`
	Resource string `yaml:"resource"`
	Title    string `yaml:"title,omitempty"`
}

// Page is a whole data-access page.
type Page struct {
	Title       string
	Description string
	Status      string
	GeneratedBy string
	GeneratedAt string
	Sources     []PageSource
	Contract    Contract
}

type generatedMark struct {
	By string `yaml:"by"`
	At string `yaml:"at"`
}

type pageFront struct {
	Type        string        `yaml:"type"`
	Title       string        `yaml:"title"`
	Description string        `yaml:"description"`
	Status      string        `yaml:"status"`
	Generated   generatedMark `yaml:"generated,flow"`
	Sources     []PageSource  `yaml:"sources"`
	DataAccess  Contract      `yaml:"data_access"`
}

// Render writes a deterministic page. Only headings are generated in the
// body: every normative statement lives in the validated metadata, so no
// sentence has to be grounded separately.
func Render(p Page) (string, error) {
	front := pageFront{Type: ConceptType, Title: p.Title, Description: p.Description, Status: p.Status,
		Generated: generatedMark{By: p.GeneratedBy, At: p.GeneratedAt}, Sources: p.Sources, DataAccess: p.Contract}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(front); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return "---\n" + buf.String() + "---\n\n# " + p.Title + "\n", nil
}

// SourcesBlock renders the frontmatter sources block.
func SourcesBlock(sources []PageSource) (string, error) {
	return blockOf("sources", sources)
}

// ContractBlock renders the data_access frontmatter block, newline ended.
func ContractBlock(c Contract) (string, error) { return blockOf(FrontmatterKey, c) }

func blockOf(key string, v any) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(map[string]any{key: v}); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// Block locates the top-level frontmatter block of key in a whole document:
// from the key's line through the lines that belong to it. It reports false
// when the text has no frontmatter or the key. The range is byte offsets into
// text, end exclusive, covering the final newline of the block.
func Block(text, key string) (start, end int, ok bool) {
	fmStart, fmEnd, has := frontmatterRange(text)
	if !has {
		return 0, 0, false
	}
	pos := fmStart
	inBlock := false
	for pos < fmEnd {
		next := strings.IndexByte(text[pos:fmEnd], '\n')
		lineEnd := fmEnd
		if next >= 0 {
			lineEnd = pos + next + 1
		}
		line := text[pos:lineEnd]
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case !inBlock && strings.HasPrefix(trimmed, key+":"):
			start, inBlock = pos, true
		case inBlock && (trimmed == "" || trimmed[0] == ' ' || trimmed[0] == '\t' || trimmed[0] == '-' || trimmed[0] == '#'):
		case inBlock:
			return start, pos, true
		}
		pos = lineEnd
	}
	if inBlock {
		return start, fmEnd, true
	}
	return 0, 0, false
}

// frontmatterRange returns the byte range in text of the frontmatter lines,
// between the two --- fences, as the shared frontmatter reader finds them (a
// leading byte order mark or blank lines included).
func frontmatterRange(text string) (start, end int, ok bool) {
	start, end, _, ok = frontmatter.Bounds(text)
	return start, end, ok
}

// StripBlock removes the top-level frontmatter block of key. Text that is
// not a whole document, or that lacks the block, is returned unchanged, so a
// block-shaped line in a body is never exempted from review.
func StripBlock(text, key string) string {
	start, end, ok := Block(text, key)
	if !ok {
		return text
	}
	return text[:start] + text[end:]
}

// ReplaceBlock swaps the frontmatter block of key for block, or inserts it
// before before when the key is absent. It reports false when neither is
// possible.
func ReplaceBlock(text, key, block, before string) (string, bool) {
	if start, end, ok := Block(text, key); ok {
		return text[:start] + block + text[end:], true
	}
	if start, _, ok := Block(text, before); ok {
		return text[:start] + block + text[start:], true
	}
	return text, false
}

// SameAccess reports whether two contracts say the same thing about access,
// ignoring the review dates that change on every confirmation.
func SameAccess(a, b Contract) bool {
	a.LastReviewed, a.ReviewDue, a.Provenance = "", "", nil
	b.LastReviewed, b.ReviewDue, b.Provenance = "", "", nil
	x, errA := ContractBlock(a)
	y, errB := ContractBlock(b)
	return errA == nil && errB == nil && x == y
}
