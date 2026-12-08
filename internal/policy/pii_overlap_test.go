package policy

import (
	"math/rand"
	"reflect"
	"sort"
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
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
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
// addresses took about 2s. A linear pass is well under the bound.
func TestFindPIIManyMatchesIsNotQuadratic(t *testing.T) {
	text := strings.Repeat("a@b.cc +14155551212 ", 1<<20/20)
	start := time.Now()
	got := FindPII(text)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("FindPII over 1 MiB took %v", elapsed)
	}
	if len(got) != 2*(1<<20/20) {
		t.Fatalf("matches = %d", len(got))
	}
}

func BenchmarkFindPIIManyMatches(b *testing.B) {
	text := strings.Repeat("a@b.cc ", 1<<20/7)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		FindPII(text)
	}
}
