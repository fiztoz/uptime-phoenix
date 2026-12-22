package domain

import "fmt"

// FailureClass names why a check failed without quoting anything the target,
// the network or the monitor's configuration supplied.
type FailureClass string

const (
	FailureTimeout       FailureClass = "timeout"
	FailureDNS           FailureClass = "dns"
	FailureConnect       FailureClass = "connect"
	FailureBlocked       FailureClass = "blocked"
	FailureTLS           FailureClass = "tls"
	FailureProxy         FailureClass = "proxy"
	FailureAuth          FailureClass = "auth"
	FailureHTTPStatus    FailureClass = "http_status"
	FailureRedirect      FailureClass = "redirect"
	FailureKeyword       FailureClass = "keyword_missing"
	FailureJSONAssertion FailureClass = "json_assertion"
)

// CheckFailure is the categorical reason for a failed check. It holds no free
// text, so a remote probe can store it where a checker message, which may carry
// credentials or a response body, must not go (#88, #379).
type CheckFailure struct {
	Class FailureClass
	// HTTPStatus is the response status for FailureHTTPStatus.
	HTTPStatus int
	// CrossHost reports a redirect that left the monitored host. The host itself
	// is response content and is deliberately absent.
	CrossHost bool
}

var failureText = map[FailureClass]string{
	FailureTimeout:       "timed out",
	FailureDNS:           "DNS lookup failed",
	FailureConnect:       "connection failed",
	FailureBlocked:       "destination address is not allowed",
	FailureTLS:           "TLS handshake failed",
	FailureProxy:         "proxy connection failed",
	FailureAuth:          "authentication setup failed",
	FailureHTTPStatus:    "unexpected HTTP status",
	FailureRedirect:      "redirect failed",
	FailureKeyword:       "keyword not found",
	FailureJSONAssertion: "JSON condition not met",
}

// Text renders the failure from fixed wording. It is empty for a missing or
// unknown class, so an unlisted value can never reach a stored message.
func (f CheckFailure) Text() string {
	text := failureText[f.Class]
	if text == "" {
		return ""
	}
	if f.Class == FailureHTTPStatus && f.HTTPStatus >= 100 && f.HTTPStatus <= 999 {
		text = fmt.Sprintf("%s %d", text, f.HTTPStatus)
	}
	switch {
	case !f.CrossHost:
		return text
	case f.Class == FailureRedirect:
		return "cross-host redirect not allowed"
	default:
		return text + ", redirected to a different host"
	}
}
