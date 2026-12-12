package notion

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// Notion's block children page size. 100 is the API maximum.
const notionBlockPageSize = 100

// notionMaxDepth bounds recursion through nested blocks. A deeper tree is
// rejected rather than stored as a silently truncated body.
const notionMaxDepth = 32

// apiString unmarshals a JSON string or null. The block and page list APIs
// return null for an absent cursor.
type apiString string

func (s *apiString) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*s = ""
		return nil
	}
	var v string
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*s = apiString(v)
	return nil
}

// notionBlock is one block from GET /v1/blocks/{id}/children. The type-named
// object (paragraph, heading_1, …) is kept raw so every official block type
// can be rendered without a struct per type.
type notionBlock struct {
	ID          string
	Type        string
	Archived    bool
	InTrash     bool
	HasChildren bool
	payload     map[string]any
}

// blockFields are the fixed fields every block carries.
type blockFields struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Archived    bool   `json:"archived"`
	InTrash     bool   `json:"in_trash"`
	HasChildren bool   `json:"has_children"`
}

// UnmarshalJSON fails closed: a block whose archived or in_trash (or any
// other fixed field) is not of its JSON type is an error, never a live block.
// The error fails the whole children list, as other malformed Notion JSON
// does, so a page with such a block is not ingested at all rather than
// ingested with trashed text or with a block silently missing. A missing or
// null flag is false, as in the page object.
func (n *notionBlock) UnmarshalJSON(data []byte) error {
	var fixed blockFields
	if err := json.Unmarshal(data, &fixed); err != nil {
		return err
	}
	*n = notionBlock{ID: fixed.ID, Type: fixed.Type, Archived: fixed.Archived, InTrash: fixed.InTrash, HasChildren: fixed.HasChildren}
	if n.Type == "" {
		return nil
	}
	// Only the type-named object is kept raw, to render it.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	body, ok := raw[n.Type]
	if !ok {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return err
	}
	n.payload = payload
	return nil
}

type blockList struct {
	Results []notionBlock `json:"results"`
	HasMore bool          `json:"has_more"`
	Next    apiString     `json:"next_cursor"`
}

// pageBody renders the page as markdown from its block children. It paginates
// each block's children and recurses into nested blocks. child_page,
// child_database and link_to_page are not followed: those are other pages,
// discovered and fetched as their own locations.
func (c *Connector) pageBody(ctx context.Context, id string) (string, error) {
	var b strings.Builder
	seen := map[string]struct{}{id: {}}
	if err := c.writeChildren(ctx, id, 0, seen, &b); err != nil {
		return "", err
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (c *Connector) writeChildren(ctx context.Context, id string, depth int, seen map[string]struct{}, b *strings.Builder) error {
	if depth > notionMaxDepth {
		return fmt.Errorf("%w: block depth", ingestion.ErrContentRejected)
	}
	cursor := ""
	for {
		q := url.Values{"page_size": {strconv.Itoa(notionBlockPageSize)}}
		if cursor != "" {
			q.Set("start_cursor", cursor)
		}
		resp, err := c.get(ctx, "/v1/blocks/"+url.PathEscape(id)+"/children", q)
		if err != nil {
			return err
		}
		var list blockList
		if err := json.Unmarshal(resp.Body, &list); err != nil {
			return fmt.Errorf("%w: blocks", ingestion.ErrUnavailable)
		}
		for i := range list.Results {
			if err := c.writeBlock(ctx, &list.Results[i], depth, seen, b); err != nil {
				return err
			}
		}
		if !list.HasMore {
			return nil
		}
		next := string(list.Next)
		if next == "" || next == cursor {
			return fmt.Errorf("%w: block pagination", ingestion.ErrUnavailable)
		}
		cursor = next
	}
}

func (c *Connector) writeBlock(ctx context.Context, blk *notionBlock, depth int, seen map[string]struct{}, b *strings.Builder) error {
	if blk.Archived || blk.InTrash {
		return nil
	}
	if line := renderBlock(blk, depth); line != "" {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		if c.cfg.MaxBytes > 0 && b.Len() > c.cfg.MaxBytes {
			return fmt.Errorf("%w: larger than %d bytes", ingestion.ErrContentRejected, c.cfg.MaxBytes)
		}
	}
	if !blk.HasChildren || !blockRecurses(blk.Type) {
		return nil
	}
	if !pageIDPattern.MatchString(blk.ID) {
		return fmt.Errorf("%w: block id", ingestion.ErrUnavailable)
	}
	if _, ok := seen[blk.ID]; ok {
		return nil
	}
	seen[blk.ID] = struct{}{}
	return c.writeChildren(ctx, blk.ID, depth+1, seen, b)
}

// blockRecurses reports whether a block's own children belong to this page.
// A child page, child database or link is a different object and is never
// inlined, including when it is not on the allowlist.
func blockRecurses(typ string) bool {
	switch typ {
	case "child_page", "child_database", "link_to_page", "unsupported", "breadcrumb", "table_of_contents":
		return false
	default:
		return true
	}
}

// renderBlock renders one block. File, image, video, pdf and audio blocks
// contribute their caption only: the bytes are not downloaded and a signed
// file URL is not stored. Bookmark, embed and link-preview URLs are text the
// author wrote, still subject to sanitising.
func renderBlock(blk *notionBlock, depth int) string {
	var text string
	switch blk.Type {
	case "heading_1":
		text = heading(1, blk.plain())
	case "heading_2":
		text = heading(2, blk.plain())
	case "heading_3":
		text = heading(3, blk.plain())
	case "heading_4":
		text = heading(4, blk.plain())
	case "bulleted_list_item":
		text = "- " + blk.plain()
	case "numbered_list_item":
		text = "1. " + blk.plain()
	case "to_do":
		text = todoLine(blk)
	case "quote", "callout":
		text = "> " + blk.plain()
	case "code":
		text = codeLine(blk)
	case "equation":
		text = equationLine(blk)
	case "divider":
		text = "---"
	case "child_page", "child_database":
		text = blk.str("title")
	case "link_to_page":
		text = linkLine(blk)
	case "bookmark", "embed", "link_preview":
		text = linkText(blk)
	case "image", "video", "file", "pdf", "audio":
		text = richPlain(blk.payload["caption"])
	case "table_row":
		text = tableRow(blk)
	default:
		// paragraph, toggle, template, synced_block, column, tab, meeting_notes
		// and any later type that carries rich_text.
		text = blk.plain()
	}
	text = strings.TrimRight(text, " \t")
	if text == "" {
		return ""
	}
	return indentLines(depth, text)
}

func heading(level int, text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return strings.Repeat("#", level) + " " + text
}

func todoLine(blk *notionBlock) string {
	box := "[ ]"
	if blk.boolean("checked") {
		box = "[x]"
	}
	return "- " + box + " " + blk.plain()
}

func codeLine(blk *notionBlock) string {
	lang := blk.str("language")
	if !codeLang(lang) {
		lang = ""
	}
	return "```" + lang + "\n" + blk.plain() + "\n```"
}

func codeLang(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '+' && r != '-' {
			return false
		}
	}
	return true
}

func equationLine(blk *notionBlock) string {
	expr := strings.TrimSpace(blk.str("expression"))
	if expr == "" {
		return ""
	}
	return "$$" + expr + "$$"
}

func linkLine(blk *notionBlock) string {
	for _, key := range []string{"page_id", "database_id", "comment_id"} {
		if id := blk.str(key); id != "" {
			return "linked " + strings.TrimSuffix(key, "_id") + " " + id
		}
	}
	return ""
}

func linkText(blk *notionBlock) string {
	caption := richPlain(blk.payload["caption"])
	u := blk.str("url")
	switch {
	case caption != "" && u != "":
		return caption + " " + u
	case caption != "":
		return caption
	default:
		return u
	}
}

func tableRow(blk *notionBlock) string {
	cells, _ := blk.payload["cells"].([]any)
	parts := make([]string, 0, len(cells))
	for _, cell := range cells {
		parts = append(parts, richPlain(cell))
	}
	return strings.Join(parts, " | ")
}

func (n *notionBlock) plain() string {
	if n.payload == nil {
		return ""
	}
	return richPlain(n.payload["rich_text"])
}

func (n *notionBlock) str(key string) string {
	if n.payload == nil {
		return ""
	}
	s, _ := n.payload[key].(string)
	return s
}

func (n *notionBlock) boolean(key string) bool {
	if n.payload == nil {
		return false
	}
	v, _ := n.payload[key].(bool)
	return v
}

func richPlain(v any) string {
	items, ok := v.([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		s, _ := m["plain_text"].(string)
		b.WriteString(s)
	}
	return b.String()
}

func indentLines(depth int, text string) string {
	if depth <= 0 {
		return text
	}
	pad := strings.Repeat("  ", depth)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = pad + line
	}
	return strings.Join(lines, "\n")
}
