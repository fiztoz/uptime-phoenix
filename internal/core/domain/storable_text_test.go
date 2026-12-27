package domain

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStorableText(t *testing.T) {
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{"plain", 0, "plain"},
		{"CN=a\x00b", 0, "CN=a\uFFFDb"},
		{"\xff\xfe", 0, "\uFFFD"},
		{"héllo", 2, "h"},
		{"\x00\x00", 3, "\uFFFD"},
		{"\x00\x00", 5, "\uFFFD"},
		{strings.Repeat("界", 100), 256, strings.Repeat("界", 85)},
	} {
		if got := StorableText(tc.in, tc.max); got != tc.want || !utf8.ValidString(got) {
			t.Errorf("StorableText(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}
