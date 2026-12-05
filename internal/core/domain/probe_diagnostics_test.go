package domain

import (
	"strings"
	"testing"
)

// TestValidReportedAgentVersion pins the durable build-text rule: running
// version evidence is 1..64 bytes of visible ASCII. A longer or non-printable
// statement is not evidence, so the contact store leaves the columns absent
// instead of storing text a diagnostic surface cannot render safely.
func TestValidReportedAgentVersion(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"semver", "0.6.10", true},
		{"dev build", "dev+2b7c1f9", true},
		{"single visible byte", "v", true},
		{"exactly the bound", strings.Repeat("a", MaxReportedAgentVersionBytes), true},
		{"one byte over the bound", strings.Repeat("a", MaxReportedAgentVersionBytes+1), false},
		{"the hello bound is not the durable bound", strings.Repeat("a", 128), false},
		{"empty", "", false},
		{"space", "0.6.10 beta", false},
		{"control", "0.6.10\x00", false},
		{"newline", "0.6.10\n", false},
		{"delete", "0.6.10\x7f", false},
		{"non ASCII", "0.6.10-\u00e9", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidReportedAgentVersion(tc.value); got != tc.want {
				t.Fatalf("ValidReportedAgentVersion(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}
