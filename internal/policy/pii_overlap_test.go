package policy

import (
	"cmp"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// findPIIReference is the original quadratic FindPII: detectors in priority
// order, and a span is kept only if it overlaps no span kept before it. The
// linear FindPII must return exactly the same spans.
func findPIIReference(text string) []PIIMatch {
	var out []PIIMatch
	for _, d := range detectors {
		for _, span := range d.find(text) {
			overlaps := false
			for _, m := range out {
				if span[0] < m.End && m.Start < span[1] {
					overlaps = true
					break
				}
			}
			if !overlaps {
				out = append(out, PIIMatch{Kind: d.kind, Start: span[0], End: span[1]})
			}
		}
	}
	slices.SortFunc(out, func(a, b PIIMatch) int { return cmp.Compare(a.Start, b.Start) })
	return out
}

func TestFindPIIOverlapPrecedence(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		// An email that holds a phone number is one email.
		{"mail +14155551212@example.test now", []string{PIIEmail}},
		// A labelled SSN that is also a NANP-shaped phone is an SSN.
		{"ssn: 123-45-6789", []string{PIIUSSSN}},
		// A card number with a phone label is a card, not a phone.
		{"phone: 4111 1111 1111 1111", []string{PIICard}},
		// A labelled SIN is a SIN: it is tried before the phone detector.
		{"tel: 130 692 544", []string{PIICASIN}},
		{"a@b.cc +44 20 7946 0958 x@y.zz", []string{PIIEmail, PIIPhone, PIIEmail}},
	}
	for _, tc := range cases {
		got := FindPII(tc.text)
		var kinds []string
		for _, m := range got {
			kinds = append(kinds, m.Kind)
		}
		if !reflect.DeepEqual(kinds, tc.want) {
			t.Errorf("%q: kinds %v, want %v", tc.text, kinds, tc.want)
		}
		if ref := findPIIReference(tc.text); !reflect.DeepEqual(got, ref) {
			t.Errorf("%q: %v, reference %v", tc.text, got, ref)
		}
	}
}

func TestFindPIIMatchesReference(t *testing.T) {
	pieces := []string{
		"a@b.cc", "+14155551212@example.test", "415-555-1212", "(415) 555-1212", "+44 20 7946 0958",
		"4111 1111 1111 1111", "123-45-6789", "ssn 123456789", "AB 12 34 56 C",
		"130 692 544", "12345678Z", "X1234567L", "2345 6789 0123", "GB82 WEST 1234 5698 7654 32", "phone: 020 7946 0958",
		"tel 415 555 1212", "1.2.3.4", "v1-2-3", " ", "-", ".", "\n", "x", "9", "@", "+",
	}
	rng := rand.New(rand.NewSource(1))
	for range 2000 {
		var b strings.Builder
		for range rng.Intn(12) + 1 {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		text := b.String()
		if got, ref := FindPII(text), findPIIReference(text); !reflect.DeepEqual(got, ref) {
			t.Fatalf("%q: %v, reference %v", text, got, ref)
		}
	}
}

// FindPII used to compare every candidate with every accepted span: 560 KB of
// addresses took about 2s.
// The check compares two input sizes instead of a wall-clock bound, so it holds
// under the race detector and on a slow runner. Four times the input costs
// about four times the work when the scan is linear and sixteen when it is
// quadratic.
func TestFindPIIManyMatchesIsNotQuadratic(t *testing.T) {
	const unit = "a@b.cc +14155551212 "
	best := func(n int) time.Duration {
		text := strings.Repeat(unit, n)
		fastest := time.Duration(1<<63 - 1)
		for range 3 {
			start := time.Now()
			got := FindPII(text)
			if elapsed := time.Since(start); elapsed < fastest {
				fastest = elapsed
			}
			if len(got) != 2*n {
				t.Fatalf("matches = %d, want %d", len(got), 2*n)
			}
		}
		return fastest
	}
	small, large := best(4096), best(4*4096)
	if large > 10*small {
		t.Fatalf("FindPII is not linear: %v for n, %v for 4n", small, large)
	}
}

func BenchmarkFindPIIManyMatches(b *testing.B) {
	text := strings.Repeat("a@b.cc ", 1<<20/7)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		FindPII(text)
	}
}
