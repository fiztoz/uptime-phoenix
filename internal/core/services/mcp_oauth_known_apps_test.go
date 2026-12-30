package services

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

const claudeCodeApp = "https://claude.ai/oauth/claude-code-client-metadata"

func knownAppBinding(t *testing.T, id, callback string) MCPOAuthBinding {
	t.Helper()
	_, b, _ := mcpOAuthFixture(t)
	b.ClientID, b.RedirectURI = id, callback
	return b
}

func TestMCPOAuthKnownAppCallbacks(t *testing.T) {
	p, err := NewMCPOAuthPolicy("https://phoenix.example", nil)
	if err != nil || !p.KnownApps() {
		t.Fatal("no registration must mean the known apps:", err)
	}
	for id, app := range mcpKnownApps {
		if !mcpStoredClientID.MatchString(id) || mcpClientID.MatchString(id) || app.name == "" || len(app.callbacks) == 0 {
			t.Fatal("unusable known app:", id)
		}
	}
	const (
		codex       = "https://chatgpt.com/oauth/codex/client.json"
		pi          = "https://pi.dev/oauth/client.json"
		hermes      = "https://nousresearch.github.io/hermes-agent/docs/oauth/client-metadata.json"
		antigravity = "https://antigravity.google/oauth/client-metadata.json"
	)
	// What the real apps sent on 2026-12-29, or publish.
	for _, ok := range [][3]string{
		{claudeCodeApp, "http://localhost:55783/callback", "Claude Code"},
		{claudeCodeApp, "http://127.0.0.1:1/callback", "Claude Code"},
		{codex, "http://127.0.0.1:54450/callback", "Codex"},
		{pi, "http://127.0.0.1:54456/callback", "Pi"},
		{hermes, "http://127.0.0.1:27890/callback", "Hermes Agent"},
		{hermes, "http://localhost:27894/callback", "Hermes Agent"},
		{antigravity, "https://antigravity.google/oauth-callback", "Google Antigravity"},
	} {
		c, err := p.ValidateAuthorization(knownAppBinding(t, ok[0], ok[1]), "code", "S256")
		if err != nil || c != (MCPOAuthClient{ID: ok[0], Name: ok[2], RedirectURI: ok[1]}) {
			t.Errorf("%s at %s: %+v, %v", ok[0], ok[1], c, err)
		}
	}
	for _, bad := range [][2]string{
		{claudeCodeApp, "http://localhost/callback"},
		{claudeCodeApp, "http://localhost:0/callback"},
		{claudeCodeApp, "http://localhost:80a/callback"},
		{claudeCodeApp, "http://localhost:55783/"},
		{claudeCodeApp, "http://localhost:55783/callback/"},
		{claudeCodeApp, "http://localhost:55783/callback?x=1"},
		{claudeCodeApp, "http://localhost:55783//callback"},
		{claudeCodeApp, "http://user@localhost:55783/callback"},
		{claudeCodeApp, "http://localhost.example:55783/callback"},
		{claudeCodeApp, "http://127.0.0.2:55783/callback"},
		{claudeCodeApp, "https://localhost:55783/callback"},
		{claudeCodeApp, "http://attacker.example:55783/callback"},
		{claudeCodeApp, "https://antigravity.google/oauth-callback"},
		{hermes, "http://127.0.0.1:27895/callback"},
		{antigravity, "http://localhost:55783/callback"},
		{antigravity, "https://antigravity.google:8443/oauth-callback"},
		{antigravity, "https://antigravity.google.example/oauth-callback"},
		{"https://claude.ai/oauth/claude-code-client-metadata/", "http://localhost:55783/callback"},
		{"https://attacker.example/client.json", "http://localhost:55783/callback"},
	} {
		if c, err := p.ValidateAuthorization(knownAppBinding(t, bad[0], bad[1]), "code", "S256"); err != ErrMCPOAuthRequest || c != (MCPOAuthClient{}) {
			t.Errorf("accepted %s at %s", bad[0], bad[1])
		}
	}
}

// An operator who lists apps allows only those, until they ask for the known ones too.
func TestMCPOAuthKnownAppsNextToRegistered(t *testing.T) {
	registered, b, _ := mcpOAuthFixture(t)
	known := knownAppBinding(t, claudeCodeApp, "http://localhost:55783/callback")
	if registered.KnownApps() || registered.validBinding(known) || !registered.validBinding(b) {
		t.Fatal("a list of apps must exclude the known ones")
	}
	both := registered.WithKnownApps()
	if !both.KnownApps() || !both.validBinding(known) || !both.validBinding(b) {
		t.Fatal("both kinds must work together")
	}
	if registered.KnownApps() {
		t.Fatal("the original policy changed")
	}
	// The any-port rule belongs to known apps. Registered callbacks stay exact.
	b.RedirectURI = strings.Replace(b.RedirectURI, "8077", "8078", 1)
	if both.validBinding(b) {
		t.Fatal("a registered callback accepted another port")
	}
}

// A known app picks its port at each sign-in, so that port must survive every step.
func TestMCPOAuthKnownAppSignIn(t *testing.T) {
	p, err := NewMCPOAuthPolicy("https://phoenix.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &decisionRecorder{}
	browser, err := NewMCPOAuthBrowser(p, strings.Repeat("k", 32), store)
	if err != nil {
		t.Fatal(err)
	}
	const callback = "http://localhost:55783/callback"
	b := knownAppBinding(t, claudeCodeApp, callback)
	cookie, err := browser.Begin(b, "code", "S256", "state")
	if err != nil {
		t.Fatal(err)
	}
	review, err := browser.Review(t.Context(), cookie, 7, "session")
	if err != nil || review.Name != "Claude Code" || review.RedirectURI != callback || review.ClientID != claudeCodeApp {
		t.Fatalf("review %+v, %v", review, err)
	}
	target, err := browser.Decide(context.Background(), cookie, 7, "session", MCPOAuthChoice{ReviewID: review.ID, Decision: "allow"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(target)
	if err != nil || !strings.HasPrefix(target, callback+"?") || u.Query().Get("code") == "" || u.Query().Get("state") != "state" {
		t.Fatalf("returned to %q, %v", target, err)
	}
	stored := store.calls[0].Approval.Binding
	if stored != b {
		t.Fatalf("stored %+v", stored)
	}
	_, _, exchange := mcpOAuthFixture(t)
	exchange.ClientID, exchange.RedirectURI = claudeCodeApp, callback
	if err := p.VerifyCodeBinding(stored, exchange); err != nil {
		t.Fatal(err)
	}
	exchange.RedirectURI = "http://localhost:55784/callback"
	if err := p.VerifyCodeBinding(stored, exchange); err != ErrMCPOAuthGrant {
		t.Fatal("exchanged for another port")
	}
	// Once the operator lists other apps, a request and a connection both end.
	other, _, _ := mcpOAuthFixture(t)
	strict, err := NewMCPOAuthBrowser(other, strings.Repeat("k", 32), store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.Review(t.Context(), cookie, 7, "session"); err != ErrMCPOAuthRequest || other.validBinding(stored) {
		t.Fatal("a known app outlived its permission")
	}
}
