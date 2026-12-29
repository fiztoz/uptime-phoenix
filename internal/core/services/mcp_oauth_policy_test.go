package services

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

func mcpOAuthFixture(t *testing.T) (*MCPOAuthPolicy, MCPOAuthBinding, MCPOAuthExchange) {
	t.Helper()
	clients := []MCPOAuthClient{
		{ID: "desktop", Name: "Desktop", RedirectURI: "http://127.0.0.1:8077/callback"},
		{ID: "browser", Name: "Browser", RedirectURI: "https://client.example/callback"},
	}
	p, err := NewMCPOAuthPolicy("https://phoenix.example/", clients)
	if err != nil {
		t.Fatal(err)
	}
	req := MCPOAuthExchange{
		ClientID: clients[0].ID, RedirectURI: clients[0].RedirectURI,
		Resource: "https://phoenix.example/api/mcp", Verifier: strings.Repeat("a", 39) + "._~-",
	}
	sum := sha256.Sum256([]byte(req.Verifier))
	b := MCPOAuthBinding{
		ClientID: req.ClientID, RedirectURI: req.RedirectURI, Resource: req.Resource,
		Scope: "mcp:read", CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}
	clients[0].Name = "replaced"
	clients[0].RedirectURI = clients[1].RedirectURI
	return p, b, req
}

func TestMCPOAuthRegistration(t *testing.T) {
	const origin = "https://phoenix.example"
	client := MCPOAuthClient{ID: "desktop", Name: "Desktop"}
	for _, callback := range []string{"http://127.0.0.1:8190/callback", "http://localhost:8190/callback", "http://[::1]:8190/callback"} {
		client.RedirectURI = callback
		if _, err := NewMCPOAuthPolicy(origin, []MCPOAuthClient{client}); err != nil {
			t.Fatal(callback, err)
		}
	}
	reject := func(origin string, clients ...MCPOAuthClient) {
		t.Helper()
		if p, err := NewMCPOAuthPolicy(origin, clients); err == nil || p != nil {
			t.Fatal("accepted invalid registration")
		}
	}
	reject(origin)
	reject(origin, client, client)
	reject(origin, MCPOAuthClient{ID: "bad id", Name: client.Name, RedirectURI: client.RedirectURI})
	reject(origin, MCPOAuthClient{ID: client.ID, Name: "bad\nname", RedirectURI: client.RedirectURI})
	reject(origin+"/untrusted-path", client)
	for _, invalid := range []string{
		"", "//client.example", "http://client.example", "http://localhost", "http://localhost/callback", "http://127.0.0.1",
		"http://localhost:0", "http://localhost.:8000", "http://LOCALHOST:8000", "http://localhost.example:8000", "http://user@localhost:8000",
		"http://127.0.0.1.example:8000", "http://[::1]:0", "https://client.example:65536",
		"https://client.example:", "https://user@client.example", "https://*.example", "https://client.example/*",
		"https://client.example?", "https://client.example?code=x", "https://client.example#",
		"https://client.example/#fragment", "https://client.example/%2f", `https://client.example\path`,
	} {
		t.Run(invalid, func(t *testing.T) {
			reject(invalid, client)
			bad := client
			bad.RedirectURI = invalid
			reject(origin, bad)
		})
	}
}

func TestMCPOAuthAuthorization(t *testing.T) {
	p, b, _ := mcpOAuthFixture(t)
	client, err := p.ValidateAuthorization(b, "code", "S256")
	if err != nil || client.Name != "Desktop" || client.RedirectURI != b.RedirectURI {
		t.Fatal("registration was not snapshotted")
	}
	reject := func(b MCPOAuthBinding, responseType, method string) {
		t.Helper()
		if c, err := p.ValidateAuthorization(b, responseType, method); err != ErrMCPOAuthRequest || c != (MCPOAuthClient{}) {
			t.Fatal("invalid authorization request returned a client or redirect")
		}
	}
	reject(b, "token", "S256")
	reject(b, "code", "plain")
	reject(b, "code", "")
	for _, scope := range []string{"", "mcp", "mcp:read ", "read", "write", "mcp:read regional:read", "ext:*"} {
		bad := b
		bad.Scope = scope
		reject(bad, "code", "S256")
	}
	for _, challenge := range []string{"", b.CodeChallenge + "=", strings.Repeat("!", 43), strings.Repeat("A", 42) + "B", b.CodeChallenge[:42] + "\n"} {
		bad := b
		bad.CodeChallenge = challenge
		reject(bad, "code", "S256")
	}
	for _, change := range []func(*MCPOAuthBinding){
		func(b *MCPOAuthBinding) { b.ClientID = "unknown" },
		func(b *MCPOAuthBinding) { b.ClientID = "browser" },
		func(b *MCPOAuthBinding) { b.RedirectURI += "/" },
		func(b *MCPOAuthBinding) { b.RedirectURI = "http://127.0.0.1:8078/callback" },
		func(b *MCPOAuthBinding) { b.RedirectURI = "http://localhost:8077/callback" }, // Same computer, but not the registered name.
		func(b *MCPOAuthBinding) { b.RedirectURI = "http://127.0.0.1:8077/%63allback" },
		func(b *MCPOAuthBinding) { b.Resource = "" },
		func(b *MCPOAuthBinding) { b.Resource = "https://phoenix.example/api/extensions/one/call/mcp" },
		func(b *MCPOAuthBinding) { b.Resource += "/" },
	} {
		bad := b
		change(&bad)
		reject(bad, "code", "S256")
	}
}

func TestMCPOAuthCodeBinding(t *testing.T) {
	p, b, req := mcpOAuthFixture(t)
	if err := p.VerifyCodeBinding(b, req); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*MCPOAuthExchange){
		func(r *MCPOAuthExchange) { r.ClientID = "browser" },
		func(r *MCPOAuthExchange) { r.Resource = "" },
		func(r *MCPOAuthExchange) { r.RedirectURI += "?extra=1" },
		func(r *MCPOAuthExchange) { r.Verifier = strings.Repeat("z", 43) },
	} {
		bad := req
		change(&bad)
		if err := p.VerifyCodeBinding(b, bad); err != ErrMCPOAuthGrant {
			t.Fatal("exchange did not match original binding")
		}
	}
	// Reject invalid verifier syntax even when its digest matches the stored challenge.
	for _, v := range []string{"", strings.Repeat("x", 42), strings.Repeat("x", 129), req.Verifier + "+"} {
		bad, stored := req, b
		bad.Verifier, stored.CodeChallenge = v, s256CodeChallenge(v)
		if err := p.VerifyCodeBinding(stored, bad); err != ErrMCPOAuthGrant {
			t.Fatal("accepted invalid verifier syntax")
		}
	}
	changed, err := NewMCPOAuthPolicy("https://phoenix.example", []MCPOAuthClient{{ID: b.ClientID, Name: "Desktop", RedirectURI: "https://client.example/other"}})
	if err != nil || changed.VerifyCodeBinding(b, req) != ErrMCPOAuthGrant {
		t.Fatal("old binding survived registration change")
	}
	b.Scope = "mcp"
	if err := p.VerifyCodeBinding(b, req); err != ErrMCPOAuthGrant {
		t.Fatal("broader stored scope survived exchange")
	}
}
