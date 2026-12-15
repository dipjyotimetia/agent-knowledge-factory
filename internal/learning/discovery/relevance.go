package discovery

import (
	"regexp"
	"strings"
	"unicode"
)

// Relevance of a source change to an item that cites the source. Drift is
// recorded per cited object, so any edit to a large page, thread or schema
// file would otherwise make every item that cites it a drift candidate. With
// learning.drift_relevance on, a change is checked against the item first: a
// change that only reformats the object, or whose changed lines share no
// distinctive token with the item, does not make that item a candidate.
//
// The check is deliberately one-sided. Anything it cannot read (no previous
// snapshot, a purged body, an object or item past the size bound) and any
// changed line without a distinctive token counts as relevant, as the
// object-level rule always did. Deletions and permission changes are always
// relevant.
const (
	// RelevanceTouches means the change may bear on the item.
	RelevanceTouches = "touches"
	// RelevanceFormatOnly means the change only moved whitespace or lines.
	RelevanceFormatOnly = "format-only"
	// RelevanceUnrelated means no changed line shares a distinctive token
	// with the item.
	RelevanceUnrelated = "unrelated"
)

// MaxRelevanceBytes bounds the text the relevance check reads from one
// snapshot or item. Past it the change is treated as relevant.
const MaxRelevanceBytes = 2 << 20

var tokenPattern = regexp.MustCompile(`[\p{L}\p{N}][\p{L}\p{N}_.\-]*[\p{L}\p{N}]|\p{N}`)

// stopWords are long words too common in documentation to tie a change to
// an item on their own.
var stopWords = map[string]bool{
	"about": true, "above": true, "after": true, "again": true, "against": true, "because": true, "before": true,
	"being": true, "below": true, "between": true, "could": true, "every": true, "first": true, "other": true,
	"should": true, "since": true, "their": true, "there": true, "these": true, "thing": true, "those": true,
	"through": true, "under": true, "until": true, "using": true, "value": true, "where": true, "which": true,
	"while": true, "would": true, "string": true, "number": true, "object": true, "array": true, "boolean": true,
	"default": true, "description": true, "example": true, "field": true, "fields": true, "following": true,
	"note": true, "notes": true, "please": true, "required": true, "section": true, "type": true, "types": true,
}

// ChangeRelevance reports whether the change from previous to current text of
// a cited object can bear on an item whose own text is item.
func ChangeRelevance(previous, current, item string) string {
	if len(previous) > MaxRelevanceBytes || len(current) > MaxRelevanceBytes || len(item) > MaxRelevanceBytes {
		return RelevanceTouches
	}
	changed := changedLines(previous, current)
	if len(changed) == 0 {
		return RelevanceFormatOnly
	}
	have := map[string]bool{}
	for _, t := range tokenPattern.FindAllString(item, -1) {
		t = strings.ToLower(t)
		have[t] = true
		for _, p := range parts(t) {
			have[p] = true
		}
	}
	for _, line := range changed {
		distinct := distinctiveTokens(line)
		if len(distinct) == 0 {
			// A changed line with nothing to compare cannot be ruled out.
			return RelevanceTouches
		}
		for _, t := range distinct {
			if have[t] {
				return RelevanceTouches
			}
			// money.amount in a schema and "amount" in the item.
			for _, p := range parts(t) {
				if have[p] {
					return RelevanceTouches
				}
			}
		}
	}
	return RelevanceUnrelated
}

// changedLines are the lines, with whitespace collapsed, that one text has
// more often than the other: removed and added lines, without their order.
// A change that only moves or reindents lines has none.
func changedLines(previous, current string) []string {
	count := map[string]int{}
	for _, l := range strings.Split(previous, "\n") {
		if l = normalizeLine(l); l != "" {
			count[l]++
		}
	}
	for _, l := range strings.Split(current, "\n") {
		if l = normalizeLine(l); l != "" {
			count[l]--
		}
	}
	var out []string
	for l, n := range count {
		if n != 0 {
			out = append(out, l)
		}
	}
	return out
}

func normalizeLine(l string) string { return strings.Join(strings.Fields(l), " ") }

// distinctiveTokens are the tokens of a line that can tie it to an item: an
// identifier (holding a digit, an underscore, a dot, a hyphen or an inner
// capital, or all capitals), a number of at least two digits, or a word of at
// least five letters that is not a stop word. They are lower-cased.
func distinctiveTokens(line string) []string {
	var out []string
	for _, t := range tokenPattern.FindAllString(line, -1) {
		if distinctive(t) {
			out = append(out, strings.ToLower(t))
		}
	}
	return out
}

func distinctive(t string) bool {
	digits, letters, upper, inner := 0, 0, 0, false
	for i, r := range t {
		switch {
		case unicode.IsDigit(r):
			digits++
		case unicode.IsLetter(r):
			letters++
			if unicode.IsUpper(r) {
				upper++
				if i > 0 {
					inner = true
				}
			}
		case r == '_' || r == '.' || r == '-':
			inner = true
		}
	}
	switch {
	case letters == 0:
		return digits >= 2
	case digits > 0 || inner:
		return true
	case upper == letters && letters >= 2:
		return true
	}
	return letters >= 5 && !stopWords[strings.ToLower(t)]
}

// parts are the pieces of a compound identifier (split at '.', '_' and '-')
// that are long enough to name something: four characters or more.
func parts(t string) []string {
	if !strings.ContainsAny(t, "._-") {
		return nil
	}
	var out []string
	for _, p := range strings.FieldsFunc(t, func(r rune) bool { return r == '.' || r == '_' || r == '-' }) {
		if len(p) >= 4 && !stopWords[p] {
			out = append(out, p)
		}
	}
	return out
}
