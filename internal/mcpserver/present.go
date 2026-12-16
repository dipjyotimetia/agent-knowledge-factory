package mcpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The read tools answer twice: structuredContent carries the full typed
// result (what sdk/go/akf and other programs read), and the text content is a
// compact Markdown rendering for a model, which most clients show it instead.
// The text keeps what a model acts on (the notice, release, warnings, titles,
// URIs, citations and the knowledge text inside untrusted blocks) and drops
// the envelope (policy and ranking versions, estimator, byte spans).

// untrustedBlock fences knowledge text in a block whose delimiter is derived
// from the text itself, so the text cannot close it early. It is the same
// shape as curator.UntrustedBlock.
func untrustedBlock(label, text string) string {
	sum := sha256.Sum256([]byte(text))
	tag := hex.EncodeToString(sum[:])[:16]
	return fmt.Sprintf("<<<UNTRUSTED %s %s>>>\n%s\n<<<END %s>>>\n", label, tag, text, tag)
}

// textResult is the result whose text content is text. The library adds the
// structured content from the handler's output.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func header(b *strings.Builder, notice, release, session string, warnings []string) {
	b.WriteString(notice)
	b.WriteString("\n")
	if release == "" {
		b.WriteString("release: none (nothing is published in this workspace yet)\n")
	} else {
		fmt.Fprintf(b, "release: %s", release)
		if session != "" {
			fmt.Fprintf(b, " · release_session_id: %s", session)
		}
		b.WriteString("\n")
	}
	if len(warnings) > 0 {
		fmt.Fprintf(b, "warnings: %s\n", strings.Join(warnings, ", "))
	}
}

func hitLine(b *strings.Builder, n int, h index.Hit) {
	fmt.Fprintf(b, "\n%d. %s — %s (%s", n, oneLine(h.Title), h.URI, h.ItemType)
	if h.TrustTier != "" {
		b.WriteString(", " + h.TrustTier)
	}
	if h.Stale {
		b.WriteString(", stale")
	}
	b.WriteString(")\n")
	if h.HeadingPath != "" {
		fmt.Fprintf(b, "section: %s\n", oneLine(h.HeadingPath))
	}
	if len(h.Warnings) > 0 {
		fmt.Fprintf(b, "warnings: %s\n", strings.Join(h.Warnings, ", "))
	}
	if h.DataAccess != nil {
		b.WriteString("data_access contract: see structured content (describes access, grants none)\n")
	}
}

// oneLine keeps a title or heading on its line in the rendering.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func searchText(out searchOut) string {
	var b strings.Builder
	header(&b, out.Notice, out.ReleaseSHA, out.ReleaseSessionID, out.Warnings)
	if len(out.Results) == 0 {
		b.WriteString("\nNo results.")
		if out.ReleaseSHA != "" {
			b.WriteString(" If the task needs this knowledge, report it with knowledge_report_gap.")
		}
		b.WriteString("\n")
		return b.String()
	}
	for i, h := range out.Results {
		hitLine(&b, i+1, h)
		if strings.TrimSpace(h.Snippet) != "" {
			b.WriteString(untrustedBlock("snippet", h.Snippet))
		}
	}
	return b.String()
}

func contextText(bundle retrieval.ContextBundle) string {
	var b strings.Builder
	header(&b, bundle.Notice, bundle.ReleaseSHA, bundle.ReleaseSessionID, bundle.Warnings)
	fmt.Fprintf(&b, "status: %s · %d of %d estimated tokens", bundle.Status, bundle.BudgetUsed, bundle.TokenBudget)
	if bundle.OmittedCount > 0 {
		fmt.Fprintf(&b, " · %d sections left out for budget", bundle.OmittedCount)
	}
	b.WriteString("\n")
	for _, it := range bundle.Items {
		fmt.Fprintf(&b, "\n[%s] %s — %s (%s, %s", it.Citation, oneLine(it.Title), it.URI, it.Reason, it.TrustTier)
		if it.Stale {
			b.WriteString(", stale")
		}
		b.WriteString(")\n")
		if it.HeadingPath != "" {
			fmt.Fprintf(&b, "section: %s\n", oneLine(it.HeadingPath))
		}
		if len(it.Warnings) > 0 {
			fmt.Fprintf(&b, "warnings: %s\n", strings.Join(it.Warnings, ", "))
		}
		b.WriteString(untrustedBlock("section", it.Text))
	}
	return b.String()
}

func getText(out getOut) string {
	var b strings.Builder
	header(&b, out.Notice, out.Revision, "", nil)
	hitLine(&b, 1, out.Hit)
	if len(out.Sources) > 0 {
		fmt.Fprintf(&b, "sources: %s\n", strings.Join(out.Sources, ", "))
	}
	b.WriteString(untrustedBlock("body", out.Body))
	return b.String()
}

func listText(out listOut) string {
	var b strings.Builder
	header(&b, out.Notice, out.ReleaseSHA, out.ReleaseSessionID, out.Warnings)
	if len(out.Items) == 0 {
		b.WriteString("\nNo items.\n")
	}
	for i, h := range out.Items {
		hitLine(&b, i+1, h)
		if d := strings.TrimSpace(h.Description); d != "" {
			b.WriteString(untrustedBlock("description", d))
		}
	}
	if out.NextCursor != "" {
		fmt.Fprintf(&b, "\nnext_cursor: %s\n", out.NextCursor)
	}
	return b.String()
}

// toolSchema is the part of a tool's input schema the argument hint reads.
type toolSchema struct {
	Properties map[string]struct {
		Type    any      `json:"type"`
		Enum    []any    `json:"enum"`
		Minimum *float64 `json:"minimum"`
		Maximum *float64 `json:"maximum"`
	} `json:"properties"`
	Required []string `json:"required"`
}

func parseToolSchema(schema any) (toolSchema, bool) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return toolSchema{}, false
	}
	var s toolSchema
	if json.Unmarshal(raw, &s) != nil {
		return toolSchema{}, false
	}
	return s, true
}

// argumentHint names what is wrong with arguments that failed a tool's input
// schema, as "field=<name> reason=<reason>". Every name it can return comes
// from the schema, never from the arguments: an argument the schema does not
// declare is reported without its name, and no value is ever repeated.
func argumentHint(schema toolSchema, raw json.RawMessage) string {
	var args map[string]json.RawMessage
	if len(raw) == 0 {
		args = map[string]json.RawMessage{}
	} else if json.Unmarshal(raw, &args) != nil {
		return "reason=not_an_object"
	}
	for _, name := range schema.Required {
		if _, ok := args[name]; !ok {
			return "field=" + name + " reason=required"
		}
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		v, ok := args[name]
		if !ok {
			continue
		}
		p := schema.Properties[name]
		if !typeMatches(p.Type, v) {
			return "field=" + name + " reason=wrong_type want=" + typeName(p.Type)
		}
		var num float64
		if json.Unmarshal(v, &num) == nil && ((p.Minimum != nil && num < *p.Minimum) || (p.Maximum != nil && num > *p.Maximum)) {
			lo, hi := 0.0, 0.0
			if p.Minimum != nil {
				lo = *p.Minimum
			}
			if p.Maximum != nil {
				hi = *p.Maximum
			}
			return fmt.Sprintf("field=%s reason=out_of_range range=%g..%g", name, lo, hi)
		}
		if len(p.Enum) > 0 {
			var got any
			if json.Unmarshal(v, &got) == nil && !slices.Contains(p.Enum, got) {
				allowed := make([]string, 0, len(p.Enum))
				for _, e := range p.Enum {
					allowed = append(allowed, fmt.Sprint(e))
				}
				return "field=" + name + " reason=invalid_value allowed=" + strings.Join(allowed, ",")
			}
		}
	}
	for name := range args {
		if _, ok := schema.Properties[name]; !ok {
			return "reason=unknown_argument (an argument is not in the input schema)"
		}
	}
	return ""
}

func typeName(t any) string {
	switch v := t.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, p := range v {
			parts = append(parts, fmt.Sprint(p))
		}
		return strings.Join(parts, "|")
	}
	return "any"
}

func typeMatches(t any, raw json.RawMessage) bool {
	var types []string
	switch v := t.(type) {
	case string:
		types = []string{v}
	case []any:
		for _, p := range v {
			types = append(types, fmt.Sprint(p))
		}
	default:
		return true
	}
	trimmed := strings.TrimSpace(string(raw))
	for _, want := range types {
		switch want {
		case "string":
			if strings.HasPrefix(trimmed, `"`) {
				return true
			}
		case "integer", "number":
			var f float64
			if json.Unmarshal(raw, &f) == nil && (want == "number" || f == float64(int64(f))) {
				return true
			}
		case "boolean":
			if trimmed == "true" || trimmed == "false" {
				return true
			}
		case "array":
			if strings.HasPrefix(trimmed, "[") {
				return true
			}
		case "object":
			if strings.HasPrefix(trimmed, "{") {
				return true
			}
		case "null":
			if trimmed == "null" {
				return true
			}
		}
	}
	return false
}
