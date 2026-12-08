package retrieval

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxTerms  = 12
	maxIdents = 8
	maxIdent  = 80
)

// terms returns the distinct lowercase letter and digit runs of a query, in
// order of appearance. Only [letters digits] survive, so a term can be placed
// in a text-search query without quoting and carries no operator.
func terms(query string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if utf8.RuneCountInString(f) < 2 || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
		if len(out) == maxTerms {
			break
		}
	}
	return out
}

// tsquery is the OR of the terms. Coverage and the ranker, not the operator,
// decide how many must match.
func tsquery(ts []string) string { return strings.Join(ts, " | ") }

// A symbol is a name that must match exactly: a camelCase or PascalCase
// field, a snake_case or UPPER_SNAKE name, or a dotted or hyphenated
// identifier such as an Avro field path, a topic or a gRPC method.
var symbolPattern = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:[.\-][A-Za-z0-9_]+)+|[a-z]+[A-Z][A-Za-z0-9]*|[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*|[A-Za-z0-9]+(?:_[A-Za-z0-9]+)+`)

// symbols extracts the exact-match candidates of a query.
func symbols(query string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range symbolPattern.FindAllString(query, -1) {
		m = strings.Trim(m, ".-_")
		if len(m) < 4 || len(m) > maxIdent || seen[m] || !hasLetter(m) {
			continue
		}
		seen[m] = true
		out = append(out, m)
		if len(out) == maxIdents {
			break
		}
	}
	slices.Sort(out)
	return out
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// symbolMatches counts the distinct symbols that occur in text as a whole name.
// A match inside a longer name does not count: movement-lifecycle is not
// movement-lifecycle-v1, and amount is not money.amount.
func symbolMatches(text string, syms []string) int {
	if len(syms) == 0 {
		return 0
	}
	lower := strings.ToLower(text)
	n := 0
	for _, sym := range syms {
		if containsName(lower, strings.ToLower(sym)) {
			n++
		}
	}
	return n
}

func containsName(text, sym string) bool {
	for from := 0; from < len(text); {
		i := strings.Index(text[from:], sym)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(sym)
		if nameBoundary(text, start, end) {
			return true
		}
		from = start + 1
	}
	return false
}

func nameBoundary(text string, start, end int) bool {
	if start > 0 {
		r, _ := utf8.DecodeLastRuneInString(text[:start])
		if isNameRune(r) {
			return false
		}
		if (r == '.' || r == '-') && start > 1 {
			p, _ := utf8.DecodeLastRuneInString(text[:start-1])
			if isNameRune(p) {
				return false
			}
		}
	}
	if end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if isNameRune(r) {
			return false
		}
		if (r == '.' || r == '-') && end+size < len(text) {
			n, _ := utf8.DecodeRuneInString(text[end+size:])
			if isNameRune(n) {
				return false
			}
		}
	}
	return true
}

func isNameRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
