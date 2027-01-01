package notifier

import (
	"strings"
	"unicode/utf16"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// Providers refuse a text that is too long, and the alert would be lost with
// it. So long texts are shortened here instead.

// textLength counts like the strictest providers do: in UTF-16 code units, where
// most emoji count twice.
func textLength(s string) int {
	n := 0
	for _, r := range s {
		n += max(1, utf16.RuneLen(r))
	}
	return n
}

// shortenText cuts s to at most limit units and marks the cut.
func shortenText(s string, limit int) string {
	if textLength(s) <= limit {
		return s
	}
	n := 0
	for i, r := range s {
		width := max(1, utf16.RuneLen(r))
		if n+width > limit-1 {
			return strings.TrimRight(s[:i], " \n\r\t") + "…"
		}
		n += width
	}
	return s
}

// shortenAlert makes the message and the check output together fit limit units.
// The link to acknowledge the alert stays whole, and an output that the message
// already holds is not sent twice when there is no room for it.
func shortenAlert(alert domain.AlertContext, limit int) domain.AlertContext {
	if textLength(alert.Message)+textLength(alert.CheckOutput) <= limit {
		return alert
	}
	message, link := alert.Message, ""
	if alert.AckURL != "" {
		line := "\nAcknowledge: " + alert.AckURL
		if strings.Contains(message, line) {
			message, link = strings.Replace(message, line, "", 1), line
			limit -= textLength(line)
		}
	}
	if strings.Contains(message, alert.CheckOutput) {
		alert.CheckOutput = ""
	}
	if room := limit - textLength(alert.CheckOutput); textLength(message) > room {
		message = shortenText(message, max(limit/2, room))
	}
	alert.CheckOutput = shortenText(alert.CheckOutput, max(1, limit-textLength(message)))
	alert.Message = message + link
	return alert
}
