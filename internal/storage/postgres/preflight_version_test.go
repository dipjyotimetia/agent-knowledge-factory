package postgres

import "testing"

func TestVersionAtLeast(t *testing.T) {
	for _, tc := range []struct {
		have, want string
		ok         bool
	}{
		{"0.8.7", "0.8.7", true},
		{"0.8.10", "0.8.7", true},
		{"0.9.0", "0.8.7", true},
		{"1.0", "0.8.7", true},
		{"0.8.6", "0.8.7", false},
		{"0.8", "0.8.7", false},
		{"0.7.4", "0.8.7", false},
		{"0.6.0", "0.8.7", false},
		{"0.8.7-dev", "0.8.7", true},
		{"", "0.8.7", false},
	} {
		if got := versionAtLeast(tc.have, tc.want); got != tc.ok {
			t.Errorf("versionAtLeast(%q, %q) = %v, want %v", tc.have, tc.want, got, tc.ok)
		}
	}
}
