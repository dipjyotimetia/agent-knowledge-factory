// Package frontmatter splits and decodes the YAML frontmatter of a Markdown
// file. The OKF bundle reader and the Agent Skills reader share it, so the two
// cannot disagree about where frontmatter ends or what YAML it may hold. It
// decodes data only: no tag is resolved to code and nothing is executed.
package frontmatter

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// Opens reports whether text starts with a frontmatter delimiter line. A
// leading UTF-8 byte order mark and blank lines before the delimiter are
// tolerated: an editor that adds either must not turn a concept into an
// untyped file that silently leaves the release.
func Opens(text string) bool {
	return opens(skipLead(text))
}

func opens(text string) bool {
	return strings.HasPrefix(text, "---\n") || strings.HasPrefix(text, "---\r\n")
}

// skipLead drops a leading byte order mark and, when a delimiter line follows
// them, any blank lines before it. Text that does not then open frontmatter
// is returned without the byte order mark only.
func skipLead(text string) string {
	text = strings.TrimPrefix(text, "\ufeff")
	rest := text
	for {
		end := strings.IndexByte(rest, '\n')
		if end < 0 || strings.TrimRight(rest[:end], " \t\r") != "" {
			break
		}
		rest = rest[end+1:]
	}
	if opens(rest) {
		return rest
	}
	return text
}

// Split returns the frontmatter and the body of text. has is false when text
// does not open with a "---" line (after an optional byte order mark and
// blank lines) or the block is never closed. The closing "---" line may end in
// "\n", "\r\n" or the end of the file.
func Split(text string) (fm, body string, has bool) {
	if !Opens(text) {
		return "", text, false
	}
	text = skipLead(text)
	start := strings.IndexByte(text, '\n') + 1
	for pos := start; pos <= len(text); {
		end := strings.IndexByte(text[pos:], '\n')
		next := len(text) + 1
		line := text[pos:]
		if end >= 0 {
			line = text[pos : pos+end]
			next = pos + end + 1
		}
		if strings.TrimSuffix(line, "\r") == "---" {
			fm = text[start:pos]
			fm = strings.TrimSuffix(strings.TrimSuffix(fm, "\n"), "\r")
			if next > len(text) {
				return fm, "", true
			}
			return fm, text[next:], true
		}
		if end < 0 {
			break
		}
		pos = next
	}
	return "", text, false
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
