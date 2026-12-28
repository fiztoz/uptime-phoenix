package domain

import (
	"strings"
	"unicode/utf8"
)

// StorableText makes text from a checked system safe to store. A NUL byte cannot be
// written to every database, and MariaDB refuses invalid UTF-8. The whole result of the
// check would be lost with it. Both become "?", because a latin1 database refuses the
// replacement character U+FFFD. A positive maxBytes cuts the text without splitting a
// character.
func StorableText(s string, maxBytes int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "?"), "\x00", "?")
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
