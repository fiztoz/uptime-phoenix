package netguard

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// proxyGuard wraps a transport's Proxy function so a proxy cannot carry a
// request to a destination the policy refuses.
//
// With a proxy, the guarded dial reaches the proxy, and the proxy dials the
// target, so the dial hook never sees the target. A local DNS pre-check cannot
// make the proxy's later answer authoritative. The guard therefore:
//
//   - refuses DNS names for restricted proxied requests, making the checked
//     IP literal the address the proxy receives;
//   - retains the local pre-check for trusted requests, whose operator-chosen
//     proxy may resolve names that this host cannot; and
//   - dials the proxy endpoint through the same policy, so using a proxy never
//     creates a persistent exemption for a later direct request. Operators can
//     allowlist an internal egress proxy for restricted traffic.
type proxyGuard struct {
	policy *Policy
	next   func(*http.Request) (*url.URL, error)
}

func (g *proxyGuard) proxy(req *http.Request) (*url.URL, error) {
	u, err := g.next(req)
	if err != nil || u == nil {
		return u, err
	}
	if err := g.policy.CheckHost(req.Context(), req.URL.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

// transportWithProxy returns a stdlib-default transport whose direct dials are
// guarded by p and whose proxied requests go through proxyFn under the
// proxyGuard rules.
func (p *Policy) transportWithProxy(proxyFn func(*http.Request) (*url.URL, error)) *http.Transport {
	g := &proxyGuard{policy: p, next: proxyFn}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = g.proxy
	t.DialContext = p.DialContext
	return t
}

// Transport returns a fresh guarded transport. It keeps the stdlib's
// HTTP(S)_PROXY / NO_PROXY handling, under the proxyGuard rules. Callers that
// change TLS settings or must not reuse connections use this; everyone else
// uses SharedTransport.
func (p *Policy) Transport() *http.Transport {
	return p.transportWithProxy(http.ProxyFromEnvironment)
}

// ProxyTransport returns a fresh guarded transport that sends every request
// through proxyURL (http, https or socks5), under the proxyGuard rules.
func (p *Policy) ProxyTransport(proxyURL *url.URL) (*http.Transport, error) {
	switch strings.ToLower(proxyURL.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy protocol %q", proxyURL.Scheme)
	}
	return p.transportWithProxy(http.ProxyURL(proxyURL)), nil
}

type sharedTransport struct{ t *http.Transport }

func newSharedTransport(p *Policy) *sharedTransport { return &sharedTransport{t: p.Transport()} }

// SharedTransport returns one pooled guarded transport per policy. Each tier
// has its own pool, so a connection opened for an admin-owned check is never
// reused by a restricted one.
func (p *Policy) SharedTransport() *http.Transport { return p.shared().t }

// Client returns an http.Client on the shared guarded transport.
func (p *Policy) Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: p.SharedTransport(), Timeout: timeout}
}
