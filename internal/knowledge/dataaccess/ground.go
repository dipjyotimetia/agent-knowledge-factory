package dataaccess

import (
	"fmt"
	"strconv"
	"strings"
)

// Field is one normative value of a contract with the path that names it.
type Field struct {
	Path  string
	Value string
}

// NormativeFields lists the values of a contract that state a fact about the
// source and therefore need evidence: identity, the registered resource, the
// tool, the policy reference, the permissions, the operation, the parameter
// names and enumerations, the validation contract and the limitations. The
// fields the server assigns (scope, classification, review dates, the access
// mode, the freshness strategy, the sources list) are not facts about the
// source and are not listed. A proposal cannot invent a value for any listed
// field: it must appear in a verified authoritative quote.
func (c Contract) NormativeFields() []Field {
	p := FrontmatterKey + "."
	var out []Field
	add := func(path, value string) {
		if value != "" {
			out = append(out, Field{Path: path, Value: value})
		}
	}
	add(p+"id", c.ID)
	add(p+"domain", c.Domain)
	add(p+"owner", c.Owner)
	add(p+"provider", c.Provider)
	add(p+"source_ref.connection_id", c.SourceRef.ConnectionID)
	add(p+"source_ref.resource_id", c.SourceRef.ResourceID)
	add(p+"access.tool", c.Access.Tool)
	add(p+"access.auth_ref", c.Access.AuthRef)
	for i, perm := range c.Access.RequiredPermissions {
		add(fmt.Sprintf("%saccess.required_permissions[%d]", p, i), perm)
	}
	add(p+"access.operation", c.Access.Operation)
	for _, name := range PropertyNames(c.Access.ParameterSchema) {
		add(p+"access.parameter_schema.properties."+name, name)
	}
	collectEnums(c.Access.ParameterSchema, p+"access.parameter_schema", &out)
	if c.Freshness.MaxAgeSeconds != nil {
		add(p+"freshness.max_age_seconds", strconv.Itoa(*c.Freshness.MaxAgeSeconds))
	}
	add(p+"validation.contract_ref", c.Validation.ContractRef)
	add(p+"validation.revision", c.Validation.Revision)
	add(p+"validation.contract_digest", c.Validation.ContractDigest)
	for i, check := range c.Validation.Checks {
		add(fmt.Sprintf("%svalidation.checks[%d]", p, i), check)
	}
	for i, l := range c.Limitations {
		add(fmt.Sprintf("%slimitations[%d]", p, i), l)
	}
	return out
}

func collectEnums(node map[string]any, path string, out *[]Field) {
	if list, ok := node["enum"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok {
				*out = append(*out, Field{Path: path + ".enum", Value: s})
			}
		}
	}
	if props, ok := node["properties"].(map[string]any); ok {
		for name, sub := range props {
			if m, ok := sub.(map[string]any); ok {
				collectEnums(m, path+".properties."+name, out)
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		collectEnums(items, path+".items", out)
	}
}

// Ungrounded returns the paths of normative values that no quote contains.
// quotes are verified spans of authoritative evidence. When previous is not
// nil, a value that is unchanged from it is already approved and is not
// asked for again, so a review that only moves dates needs no new quote.
// Matching is by whole token for identifiers and by normalised substring for
// sentences, so "kafka" is not found inside "kafka.consume" and a limitation
// must be quoted whole.
func (c Contract) Ungrounded(quotes []string, previous *Contract) []string {
	norm := make([]string, len(quotes))
	for i, q := range quotes {
		norm[i] = strings.Join(strings.Fields(q), " ")
	}
	had := map[Field]bool{}
	if previous != nil {
		for _, f := range previous.NormativeFields() {
			had[f] = true
		}
	}
	var missing []string
	for _, f := range c.NormativeFields() {
		if had[f] {
			continue
		}
		if !inQuotes(f.Value, norm) {
			missing = append(missing, f.Path)
		}
	}
	return missing
}

func inQuotes(value string, quotes []string) bool {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return true
	}
	sentence := strings.Contains(value, " ")
	for _, q := range quotes {
		if sentence {
			if strings.Contains(strings.TrimRight(q, "."), strings.TrimRight(value, ".")) {
				return true
			}
			continue
		}
		if hasToken(q, value) {
			return true
		}
	}
	return false
}

// hasToken reports whether tok occurs in text as a whole identifier: not
// inside a longer name made of letters, digits, underscore, hyphen or dot.
func hasToken(text, tok string) bool {
	for from := 0; ; {
		at := strings.Index(text[from:], tok)
		if at < 0 {
			return false
		}
		start, end := from+at, from+at+len(tok)
		if (start == 0 || !identChar(text, start-1, true)) && (end == len(text) || !identChar(text, end, false)) {
			return true
		}
		from = start + 1
		if from >= len(text) {
			return false
		}
	}
}

// identChar reports whether the byte at i continues an identifier. A dot only
// does when an alphanumeric follows it (or precedes it, looking backwards), so
// a sentence's closing full stop is not part of the name before it.
func identChar(text string, i int, backwards bool) bool {
	c := text[i]
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		return true
	case c == '.':
		j := i + 1
		if backwards {
			j = i - 1
		}
		if j < 0 || j >= len(text) {
			return false
		}
		n := text[j]
		return n >= 'a' && n <= 'z' || n >= 'A' && n <= 'Z' || n >= '0' && n <= '9'
	}
	return false
}
