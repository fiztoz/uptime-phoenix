package checker

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// maxHTTPRedirects matches the limit net/http applies on its own.
const maxHTTPRedirects = 10

var errTooManyRedirects = fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)

// redirectTrace remembers where a check was sent. Only host names are kept: a
// Location path, query or userinfo can hold a session or token, and check
// messages are visible to everyone who can view the monitor.
type redirectTrace struct {
	origin   string // host of the monitor URL
	target   string // host of the last redirect; "" when there was none
	hops     int    // redirects followed
	followed bool   // false when follow_redirects=false stopped at the first
}

// traceRedirects records the redirects client takes from here on and keeps its
// redirect policy. Attach it after authentication, whose token request shares
// the client.
func traceRedirects(client *http.Client, origin *url.URL) *redirectTrace {
	trace := &redirectTrace{origin: redirectHost(origin)}
	policy := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		trace.target = redirectHost(req.URL)
		if policy != nil {
			if err := policy(req, via); err != nil {
				return err
			}
		} else if len(via) >= maxHTTPRedirects {
			return errTooManyRedirects
		}
		trace.hops, trace.followed = len(via), true
		return nil
	}
	return trace
}

// crossHost reports a redirect that left the monitored host. An added or
// dropped "www." is the usual apex redirect, not another host.
func (t *redirectTrace) crossHost() bool {
	return t.target != "" && strings.TrimPrefix(t.target, "www.") != strings.TrimPrefix(t.origin, "www.")
}

// describe returns the redirect as a short clause, or "" when it says nothing
// useful. The host comes from the response, so like other response content
// (#88) it is named only when revealHost is set.
func (t *redirectTrace) describe(revealHost bool) string {
	cross := t.crossHost()
	named := revealHost && t.target != unnamedHost
	switch {
	case t.target == "":
		return ""
	case t.followed && !cross:
		return ""
	case t.followed:
		hops := "1 hop"
		if t.hops != 1 {
			hops = fmt.Sprintf("%d hops", t.hops)
		}
		if named {
			return fmt.Sprintf("redirected to different host %s after %s", t.target, hops)
		}
		return "redirected to a different host after " + hops
	case named:
		return "redirects to host " + t.target
	case cross:
		return "redirects to a different host"
	default:
		return "redirects on the same host"
	}
}

// annotate appends the redirect to a check message.
func (t *redirectTrace) annotate(message string, revealHost bool) string {
	if note := t.describe(revealHost); note != "" {
		return message + " (" + note + ")"
	}
	return message
}

// requestError describes a failed request. After a redirect, net/http's error
// quotes the URL it was sent to, so only the underlying cause is kept.
func (t *redirectTrace) requestError(err error, revealHost bool) string {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return t.annotate("request failed: "+err.Error(), revealHost)
	}
	if isInvalidLocation(err) {
		return "request failed: the redirect has an invalid Location header"
	}
	if t.target == "" {
		return "request failed: " + err.Error()
	}
	return t.annotate("request failed: "+urlErr.Err.Error(), revealHost)
}

// requestFailure is requestError as a category.
func (t *redirectTrace) requestFailure(err error) domain.CheckFailure {
	if errors.Is(err, errTooManyRedirects) || isInvalidLocation(err) {
		return domain.CheckFailure{Class: domain.FailureRedirect}
	}
	failure := classifyFailure(err)
	failure.CrossHost = t.crossHost()
	return failure
}

// isInvalidLocation recognizes net/http's untyped error, which quotes the header.
func isInvalidLocation(err error) bool {
	var urlErr *url.Error
	return errors.As(err, &urlErr) && strings.Contains(urlErr.Err.Error(), "Location header")
}

// unnamedHost stands for a host that is not safe to print. It never equals the
// monitored host, so the redirect still counts as leaving it.
const unnamedHost = "?"

// redirectHost normalizes a URL's host name without its port.
func redirectHost(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || len(host) > 253 {
		return unnamedHost
	}
	for _, r := range host {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && !strings.ContainsRune(".-_:", r) {
			return unnamedHost
		}
	}
	return host
}
