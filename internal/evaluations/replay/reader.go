package replay

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// Knowledge statuses, as retrieval reports them.
const (
	StatusOK          = retrieval.StatusOK
	StatusNoAnswer    = retrieval.StatusNoAnswer
	StatusConflicting = retrieval.StatusConflicting
)

// Knowledge is what retrieval returned for one task: approved text as
// untrusted reference data, with the citations of the spans it came from.
type Knowledge struct {
	Status    string          `json:"status"`
	Items     []KnowledgeItem `json:"items"`
	Citations []Citation      `json:"citations"`
	Warnings  []string        `json:"warnings,omitempty"`
	// ReleaseSHA is the release the bundle was read from. It is evaluator
	// metadata: a runner does not put it in a prompt.
	ReleaseSHA string `json:"release_sha,omitempty"`
}

// KnowledgeItem is one cited span of approved text.
type KnowledgeItem struct {
	URI       string `json:"uri"`
	SectionID string `json:"section_id"`
	Title     string `json:"title"`
	Type      string `json:"type"`
	Text      string `json:"text"`
	Stale     bool   `json:"stale,omitempty"`
	// Contract is the typed data-access contract of the item, when it is one.
	Contract *Contract `json:"contract,omitempty"`
}

// Contract is the part of a data-access contract an agent needs to build a
// call: the tool and its parameters. It is metadata. It grants nothing.
type Contract struct {
	Tool     string            `json:"tool"`
	Params   map[string]string `json:"params"`
	Required []string          `json:"required"`
}

// Citation is the reference to one cited span, in the shape of an experience
// knowledge reference.
type Citation struct {
	URI        string `json:"uri"`
	ReleaseSHA string `json:"release_sha,omitempty"`
	SectionID  string `json:"section_id,omitempty"`
}

// ContextQuery is a task-time retrieval. The reader is bound to one pinned
// release or private candidate, so the query names neither.
type ContextQuery struct {
	Query       string
	TaskKind    string
	TokenBudget int
}

// KnowledgeReader is the scoped, read-only capability a runner gets. It is
// bound by its constructor to one pinned release or one private candidate and
// cannot read another revision, another workspace or Git. It is not the public
// MCP read tool.
type KnowledgeReader interface {
	Context(ctx context.Context, q ContextQuery) (Knowledge, error)
}

// EmptyReader is the explicit no-knowledge arm: a workspace with no release to
// compare against, or a control arm. It returns no_answer for every query.
type EmptyReader struct{}

// Context implements KnowledgeReader.
func (EmptyReader) Context(context.Context, ContextQuery) (Knowledge, error) {
	return Knowledge{Status: StatusNoAnswer}, nil
}

// ErrArmUnavailable means the release or candidate an arm is pinned to could
// not be read: it does not exist for this workspace, it has expired, or it is
// not being served. A read that selects no revision answers with nothing, and
// nothing must never be mistaken for "the knowledge has no answer", so the
// reader refuses it and the trial is invalid.
var ErrArmUnavailable = errors.New("replay: the pinned release or candidate is unavailable")

// RetrievalReader reads through the production retrieval engine and one
// evaluation source (a pinned release or a private candidate), so a candidate
// and its baseline are ranked by the same code and configuration. Withdrawal,
// source permission and lifecycle are applied by the read itself.
type RetrievalReader struct {
	Engine retrieval.Engine
	Source retrieval.Source
}

// Context implements KnowledgeReader.
func (r RetrievalReader) Context(ctx context.Context, q ContextQuery) (Knowledge, error) {
	bundle, err := r.Engine.Context(ctx, r.Source, retrieval.ContextRequest{Query: q.Query, TaskKind: q.TaskKind, TokenBudget: q.TokenBudget})
	if err != nil {
		return Knowledge{}, err
	}
	if bundle.ReleaseSHA == "" {
		return Knowledge{}, ErrArmUnavailable
	}
	return FromBundle(bundle), nil
}

// FromBundle converts a retrieval bundle to the agent-facing form.
func FromBundle(b retrieval.ContextBundle) Knowledge {
	k := Knowledge{Status: b.Status, Warnings: b.Warnings, ReleaseSHA: b.ReleaseSHA}
	for _, it := range b.Items {
		item := KnowledgeItem{URI: it.URI, SectionID: it.SectionID, Title: it.Title, Type: it.Type, Text: it.Text, Stale: it.Stale}
		if da := it.DataAccess; da != nil {
			item.Contract = contractOf(da.Access.Tool, da.Access.ParameterSchema)
		}
		k.Items = append(k.Items, item)
	}
	for _, c := range b.Citations {
		k.Citations = append(k.Citations, Citation{URI: c.URI, ReleaseSHA: c.ReleaseSHA, SectionID: c.SectionID})
	}
	return k
}

func contractOf(tool string, schema map[string]any) *Contract {
	c := &Contract{Tool: tool, Params: map[string]string{}}
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, def := range props {
			typ := "any"
			if m, ok := def.(map[string]any); ok {
				if s, ok := m["type"].(string); ok {
					typ = s
				}
			}
			c.Params[name] = typ
		}
	}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				c.Required = append(c.Required, s)
			}
		}
	}
	return c
}

// Text is the retrieved text, items separated by blank lines.
func (k Knowledge) Text() string {
	parts := make([]string, len(k.Items))
	for i, it := range k.Items {
		parts[i] = it.Text
	}
	return strings.Join(parts, "\n\n")
}

// find returns the first submatch of every match of re across the retrieved
// text, without duplicates. Policies read typed facts with it.
func (k Knowledge) find(re *regexp.Regexp) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(k.Text(), -1) {
		if len(m) > 1 && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// mentions reports whether the retrieved text matches re.
func (k Knowledge) mentions(re *regexp.Regexp) bool { return re.MatchString(k.Text()) }

// contract is the first typed data-access contract in the bundle.
func (k Knowledge) contract() *Contract {
	for _, it := range k.Items {
		if it.Contract != nil {
			return it.Contract
		}
	}
	return nil
}

// query is the retrieval query of a task: its prompt, bounded to the engine's
// query limit on a rune boundary.
func query(task TaskCaseV1) string {
	r := []rune(strings.TrimSpace(task.TaskPrompt))
	if len(r) > retrieval.MaxQueryRunes {
		r = r[:retrieval.MaxQueryRunes]
	}
	return string(r)
}

func taskKindHint(kind string) string {
	switch kind {
	case KindProcedureDiscovery, KindRetryCompensation:
		return retrieval.TaskProcedure
	case KindDataAccess:
		return retrieval.TaskDataAccess
	}
	return retrieval.TaskAnswer
}
