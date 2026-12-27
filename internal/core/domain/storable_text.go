package domain

import (
	"strings"
	"unicode/utf8"
)

// StorableText makes text from a checked system safe to store. A NUL byte cannot be
// written to the database, and MariaDB refuses invalid UTF-8. The whole result of the
// check would be lost with it. Both become the replacement character. A positive
// maxBytes cuts the text without splitting a character.
func StorableText(s string, maxBytes int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
