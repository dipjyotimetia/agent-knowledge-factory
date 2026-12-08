package feedback

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode/utf8"
)

// Stages of a human change to a proposal.
const (
	StageReviewEdit = "review-edit" // proposed tree to the approved pull request head
	StageMergeEdit  = "merge-edit"  // approved head to the merged tree
)

// Change kinds.
const (
	ChangeAddition    = "addition"
	ChangeDeletion    = "deletion"
	ChangeReplacement = "replacement"
)

// Bounds on the semantic diff.
const (
	// MaxChangesPerPR bounds the changes recorded for one pull request.
	MaxChangesPerPR = 20
	maxHunkLines    = 200
	maxLCSCells     = 250_000
	maxExcerptLine  = 200
	maxExcerptBytes = 1000
)

// Change is one hunk of a human edit. Removed and Added are the lines of the
// hunk after whitespace normalisation. The digest binds the stage, path, kind
// and exact lines, so the same edit is the same change on every replay.
type Change struct {
	Path    string
	Stage   string
	Kind    string
	Removed []string
	Added   []string
	Digest  string
}

func lines(body string, present bool) []string {
	if !present || body == "" {
		return nil
	}
	body = strings.ReplaceAll(body, "\r\n", "\n")
	parts := strings.Split(strings.TrimRight(body, "\n"), "\n")
	for i := range parts {
		parts[i] = strings.TrimRight(parts[i], " \t")
	}
	return parts
}

// DiffFile returns the hunks that turn from into to. Matching lines are
// aligned by longest common subsequence, so a moved or reworded sentence is a
// replacement and not a delete plus an unrelated add. A hunk of only blank
// lines is whitespace and is dropped. A very large inner region is one hunk.
func DiffFile(path, stage, from string, fromOK bool, to string, toOK bool) []Change {
	a, b := lines(from, fromOK), lines(to, toOK)
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	endA, endB := len(a), len(b)
	for endA > start && endB > start && a[endA-1] == b[endB-1] {
		endA--
		endB--
	}
	ma, mb := a[start:endA], b[start:endB]
	if len(ma) == 0 && len(mb) == 0 {
		return nil
	}
	var out []Change
	emit := func(removed, added []string) {
		if blank(removed) && blank(added) {
			return
		}
		kind := ChangeReplacement
		switch {
		case len(removed) == 0:
			kind = ChangeAddition
		case len(added) == 0:
			kind = ChangeDeletion
		}
		out = append(out, newChange(path, stage, kind, removed, added))
	}
	if len(ma)*len(mb) > maxLCSCells {
		emit(ma, mb)
		return out
	}
	// dp[i][j] is the LCS length of ma[i:] and mb[j:].
	dp := make([][]int, len(ma)+1)
	for i := range dp {
		dp[i] = make([]int, len(mb)+1)
	}
	for i, m := range slices.Backward(ma) {
		for j := len(mb) - 1; j >= 0; j-- {
			if m == mb[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var removed, added []string
	flush := func() {
		if len(removed) > 0 || len(added) > 0 {
			emit(removed, added)
		}
		removed, added = nil, nil
	}
	i, j := 0, 0
	for i < len(ma) || j < len(mb) {
		switch {
		case i < len(ma) && j < len(mb) && ma[i] == mb[j]:
			flush()
			i++
			j++
		case j < len(mb) && (i == len(ma) || dp[i][j+1] >= dp[i+1][j]):
			added = append(added, mb[j])
			j++
		default:
			removed = append(removed, ma[i])
			i++
		}
	}
	flush()
	return out
}

func blank(in []string) bool {
	for _, l := range in {
		if strings.TrimSpace(l) != "" {
			return false
		}
	}
	return true
}

func newChange(path, stage, kind string, removed, added []string) Change {
	if len(removed) > maxHunkLines {
		removed = removed[:maxHunkLines]
	}
	if len(added) > maxHunkLines {
		added = added[:maxHunkLines]
	}
	h := sha256.New()
	for _, part := range []string{"akf-feedback-diff/v1", stage, path, kind, strings.Join(removed, "\n"), "\x00", strings.Join(added, "\n")} {
		h.Write([]byte(part))
		h.Write([]byte{'\n'})
	}
	return Change{Path: path, Stage: stage, Kind: kind, Removed: removed, Added: added, Digest: hex.EncodeToString(h.Sum(nil))}
}

// DiffTrees compares two trees on the given paths in sorted order. A path
// absent from a tree is an empty file there.
func DiffTrees(from, to map[string]string, paths []string, stage string) []Change {
	sorted := append([]string(nil), paths...)
	slices.Sort(sorted)
	var out []Change
	for i, p := range sorted {
		if i > 0 && p == sorted[i-1] {
			continue
		}
		fb, fok := from[p]
		tb, tok := to[p]
		out = append(out, DiffFile(p, stage, fb, fok, tb, tok)...)
	}
	return out
}

// excerpt renders a change as short bounded text for a reviewer. It is
// sanitised again before storage, and it never enters a prompt or Git.
func (c Change) excerpt() string {
	var b strings.Builder
	b.WriteString("Human " + c.Kind + " in " + c.Path + ".")
	write := func(label string, in []string) {
		if len(in) == 0 {
			return
		}
		b.WriteString(" " + label + ":")
		for _, l := range in {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			l = clipText(l, maxExcerptLine)
			b.WriteString(" " + l)
			if b.Len() >= maxExcerptBytes {
				return
			}
		}
	}
	write("removed", c.Removed)
	write("added", c.Added)
	return clipText(b.String(), maxExcerptBytes)
}

// clipText cuts to at most n bytes without splitting a UTF-8 sequence.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
