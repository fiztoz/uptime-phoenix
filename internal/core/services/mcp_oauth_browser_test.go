package services

import (
	"strings"
	"testing"
	"time"
)

func TestMCPOAuthBrowserHandoff(t *testing.T) {
	p, b, _ := mcpOAuthFixture(t)
	random := func() string {
		t.Helper()
		value, err := randomToken()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	installation, login := random(), random()
	if _, err := NewMCPOAuthBrowser(p, "", &decisionRecorder{}); err == nil {
		t.Fatal("empty key accepted")
	}
	start := time.Unix(1700000000, 0)
	at := start
	newBrowser := func(policy *MCPOAuthPolicy, key string) *MCPOAuthBrowser {
		t.Helper()
		s, err := NewMCPOAuthBrowser(policy, key, &decisionRecorder{})
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return at }
		return s
	}
	issuer, replica := newBrowser(p, installation), newBrowser(p, installation)
	for _, invalid := range []string{"", "a\nb", strings.Repeat("s", 513), "\x7f"} {
		if value, err := issuer.Begin(b, "code", "S256", invalid); err != ErrMCPOAuthRequest || value != "" {
			t.Fatal("invalid state accepted")
		}
	}
	// A maximum-length callback and worst-case JSON escaping must still fit.
	long := p.clients[b.ClientID]
	long.RedirectURI += strings.Repeat("a", 2048-len(long.RedirectURI))
	longPolicy, err := NewMCPOAuthPolicy(issuer.Origin(), []MCPOAuthClient{long})
	if err != nil {
		t.Fatal(err)
	}
	longBinding := b
	longBinding.RedirectURI = long.RedirectURI
	if _, err := newBrowser(longPolicy, installation).Begin(longBinding, "code", "S256", strings.Repeat("&", 512)); err != nil {
		t.Fatal("valid request exceeded browser handoff budget")
	}
	const state = "client-state /?&=+ #opaque"
	begin := func() string {
		t.Helper()
		value, err := issuer.Begin(b, "code", "S256", state)
		if err != nil || strings.Contains(value, state) {
			t.Fatal("request seal failed")
		}
		return value
	}
	first, second := begin(), begin()
	if first == second {
		t.Fatal("identical browser requests must be distinct")
	}
	opened, err := replica.open(first)
	if err != nil || string(opened.State) != state || opened.Challenge != b.CodeChallenge {
		t.Fatal("request round trip lost state or challenge")
	}
	review := func(s *MCPOAuthBrowser, value string, uid int64, session string) MCPOAuthReview {
		t.Helper()
		got, err := s.Review(t.Context(), value, uid, session)
		if err != nil || got.ID == "" || got.Scope != "mcp:read" || got.ClientID != b.ClientID || got.RedirectURI != b.RedirectURI || got.Name != "Desktop" || got.Resource != b.Resource {
			t.Fatal("invalid review")
		}
		return got
	}
	if got := review(issuer, first, 1, login).ExpiresIn; got != int64(MCPOAuthBrowserTTL/time.Second) {
		t.Fatal("fresh request must report its full lifetime:", got)
	}
	id := review(issuer, first, 1, login).ID
	if review(replica, first, 1, login).ID != id || review(replica, first, 2, login).ID == id || review(replica, first, 1, random()).ID == id || review(replica, second, 1, login).ID == id {
		t.Fatal("review not bound to exact request, account and session")
	}
	deny := func(s *MCPOAuthBrowser, value string) {
		t.Helper()
		if got, err := s.Review(t.Context(), value, 1, login); err != ErrMCPOAuthRequest || got != (MCPOAuthReview{}) {
			t.Fatal("invalid request yielded a review")
		}
	}
	deny(replica, first+"=")
	deny(replica, first[:len(first)-1])
	deny(replica, strings.Repeat("a", maxMCPBrowserCookie+1))
	deny(newBrowser(p, random()), first)
	for _, change := range []string{"audience", "redirect", "name"} {
		client := p.clients[b.ClientID]
		origin := issuer.Origin()
		switch change {
		case "audience":
			origin = "https://other.example"
		case "name":
			client.Name = "Replaced"
		case "redirect":
			client.RedirectURI += "/other"
		}
		changed, err := NewMCPOAuthPolicy(origin, []MCPOAuthClient{client})
		if err != nil {
			t.Fatal(err)
		}
		deny(newBrowser(changed, installation), first)
	}
	at = start.Add(-time.Second)
	deny(replica, first)
	at = start.Add(MCPOAuthBrowserTTL - time.Second)
	if got := review(replica, first, 1, login).ExpiresIn; got != 1 {
		t.Fatal("remaining lifetime must count from issuance, not review:", got)
	}
	at = start.Add(MCPOAuthBrowserTTL)
	deny(replica, first)
}
