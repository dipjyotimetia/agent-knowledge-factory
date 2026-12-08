// Package frontmatter splits and decodes the YAML frontmatter of a Markdown
// file. The OKF bundle reader, the Agent Skills reader, the curator and the
// data-access renderer share it, so they cannot disagree about where
// frontmatter starts or ends or what YAML it may hold. It decodes data only:
// no tag is resolved to code and nothing is executed.
package frontmatter

import (
	"strings"

	"go.yaml.in/yaml/v3"
)

const bom = "\ufeff"

// Opens reports whether text starts a frontmatter block: a "---" line at the
// start, after an optional UTF-8 byte order mark. Such a block that is never
// closed is an error to the bundle reader. Blank lines before the delimiter
// are tolerated too, so an editor that adds them does not turn a concept into
// an untyped file, but only when the block is closed: after blank lines an
// unclosed "---" is a horizontal rule, not frontmatter.
func Opens(text string) bool {
	if opens(strings.TrimPrefix(text, bom)) {
		return true
	}
	_, _, _, ok := Bounds(text)
	return ok
}

func opens(text string) bool {
	return strings.HasPrefix(text, "---\n") || strings.HasPrefix(text, "---\r\n")
}

// Bounds locates the frontmatter of text by byte offsets into text itself, so
// a caller that verifies spans against the stored bytes keeps exact offsets.
// The frontmatter lines are text[fmStart:fmEnd] (fmEnd is the start of the
// closing "---" line, so the last line keeps its newline) and the body is
// text[bodyStart:], always a suffix of text. ok is false when text has no
// closed frontmatter block.
func Bounds(text string) (fmStart, fmEnd, bodyStart int, ok bool) {
	lead := 0
	if strings.HasPrefix(text, bom) {
		lead = len(bom)
	}
	rest := text[lead:]
	if !opens(rest) {
		for {
			end := strings.IndexByte(rest, '\n')
			if end < 0 || strings.TrimRight(rest[:end], " \t\r") != "" {
				break
			}
			lead += end + 1
			rest = rest[end+1:]
		}
		if !opens(rest) {
			return 0, 0, 0, false
		}
	}
	start := strings.IndexByte(rest, '\n') + 1
	for pos := start; pos <= len(rest); {
		end := strings.IndexByte(rest[pos:], '\n')
		next := len(rest)
		line := rest[pos:]
		if end >= 0 {
			line = rest[pos : pos+end]
			next = pos + end + 1
		}
		if strings.TrimSuffix(line, "\r") == "---" {
			return lead + start, lead + pos, lead + next, true
		}
		if end < 0 {
			break
		}
		pos = next
	}
	return 0, 0, 0, false
}

// Split returns the frontmatter and the body of text. has is false when text
// has no closed frontmatter block (see Opens); body is then text unchanged.
// The closing "---" line may end in "\n", "\r\n" or the end of the file.
func Split(text string) (fm, body string, has bool) {
	fmStart, fmEnd, bodyStart, ok := Bounds(text)
	if !ok {
		return "", text, false
	}
	fm = strings.TrimSuffix(strings.TrimSuffix(text[fmStart:fmEnd], "\n"), "\r")
	return fm, text[bodyStart:], true
}

// Parse decodes frontmatter that must be a YAML mapping. It refuses duplicate
// keys at any depth and custom tags. problems holds one message per defect;
// meta is nil whenever problems is not empty.
func Parse(fm string) (meta map[string]any, problems []string) {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(fm), &node); err != nil {
		return nil, []string{"frontmatter is not YAML: " + err.Error()}
	}
	if len(node.Content) == 0 {
		return map[string]any{}, nil
	}
	root := node.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, []string{"frontmatter is not a mapping"}
	}
	if dups := duplicateKeys(root, ""); len(dups) > 0 {
		out := make([]string, 0, len(dups))
		for _, key := range dups {
			out = append(out, "duplicate frontmatter key "+key)
		}
		return nil, out
	}
	if tags := customTags(root); len(tags) > 0 {
		out := make([]string, 0, len(tags))
		for _, tag := range tags {
			out = append(out, "custom YAML tag "+tag)
		}
		return nil, out
	}
	if err := root.Decode(&meta); err != nil {
		return nil, []string{"frontmatter decode: " + err.Error()}
	}
	if meta == nil {
		meta = map[string]any{}
	}
	return meta, nil
}

func duplicateKeys(node *yaml.Node, prefix string) []string {
	if node.Kind != yaml.MappingNode {
		var found []string
		for _, child := range node.Content {
			found = append(found, duplicateKeys(child, prefix)...)
		}
		return found
	}
	seen := map[string]struct{}{}
	var found []string
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		if _, ok := seen[key]; ok {
			found = append(found, full)
		}
		seen[key] = struct{}{}
		found = append(found, duplicateKeys(node.Content[i+1], full)...)
	}
	return found
}

func customTags(node *yaml.Node) []string {
	var found []string
	if node.Tag != "" && !strings.HasPrefix(node.Tag, "!!") && node.Tag != "!" {
		found = append(found, node.Tag)
	}
	for _, child := range node.Content {
		found = append(found, customTags(child)...)
	}
	return found
}
