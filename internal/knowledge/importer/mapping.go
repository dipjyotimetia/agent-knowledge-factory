package importer

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Assignment is the metadata the importer stamps on an item. Empty fields
// fall through to the next, less specific, layer.
type Assignment struct {
	Owner  string   `yaml:"owner" json:"owner,omitempty"`
	Domain string   `yaml:"domain" json:"domain,omitempty"`
	Type   string   `yaml:"type" json:"type,omitempty"`
	Tags   []string `yaml:"tags" json:"tags,omitempty"`
}

// Rule assigns metadata to every source whose path starts with Match. The
// path is the source label, a slash, then the path under the input root
// (for example "wiki/payments/limits.html").
type Rule struct {
	Match      string `yaml:"match"`
	Assignment `yaml:",inline"`
}

// Mapping is the optional --mapping file. Precedence, most specific first:
// the longest matching rule, then command-line flags, then defaults.
type Mapping struct {
	Defaults Assignment `yaml:"defaults"`
	Rules    []Rule     `yaml:"rules"`
}

// maxMappingBytes bounds the mapping file.
const maxMappingBytes = 1 << 20

// LoadMapping reads a mapping file. Unknown keys are an error, so a typo does
// not silently drop an owner.
func LoadMapping(path string) (*Mapping, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("mapping: %w", err)
	}
	if info.Size() > maxMappingBytes {
		return nil, fmt.Errorf("mapping: file is larger than %d bytes", maxMappingBytes)
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-supplied local path
	if err != nil {
		return nil, fmt.Errorf("mapping: %w", err)
	}
	return ParseMapping(raw)
}

// ParseMapping decodes mapping YAML.
func ParseMapping(raw []byte) (*Mapping, error) {
	var m Mapping
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("mapping: %w", err)
	}
	for i, r := range m.Rules {
		if strings.TrimSpace(r.Match) == "" {
			return nil, fmt.Errorf("mapping: rule %d has no match", i+1)
		}
	}
	return &m, nil
}

// resolve returns the assignment for a source path.
func resolve(m *Mapping, flags Assignment, source string) Assignment {
	out := Assignment{}
	layers := []Assignment{}
	if m != nil {
		rules := append([]Rule(nil), m.Rules...)
		slices.SortStableFunc(rules, func(a, b Rule) int { return cmp.Compare(len(b.Match), len(a.Match)) })
		for _, r := range rules {
			if strings.HasPrefix(source, r.Match) {
				layers = append(layers, r.Assignment)
				break
			}
		}
	}
	layers = append(layers, flags)
	if m != nil {
		layers = append(layers, m.Defaults)
	}
	for _, l := range layers {
		if out.Owner == "" {
			out.Owner = strings.TrimSpace(l.Owner)
		}
		if out.Domain == "" {
			out.Domain = strings.TrimSpace(l.Domain)
		}
		if out.Type == "" {
			out.Type = strings.TrimSpace(l.Type)
		}
	}
	seen := map[string]bool{}
	for _, l := range layers {
		for _, t := range l.Tags {
			t = strings.TrimSpace(t)
			if t != "" && !seen[t] {
				seen[t] = true
				out.Tags = append(out.Tags, t)
			}
		}
	}
	if out.Type == "" {
		out.Type = DefaultType
	}
	return out
}
