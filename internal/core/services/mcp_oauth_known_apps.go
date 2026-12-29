package services

import "strings"

// mcpKnownApp is an MCP app Phoenix recognizes without operator registration.
// Its ID is the URL of the Client ID Metadata Document its maker publishes, which
// the app sends by itself when the server advertises support. Users then need no
// app ID, callback port or key.
//
// Phoenix never fetches that document: these are copies, checked on 2026-12-29. So
// sign-in works without internet access, no request can make the hub call a URL, and
// an app that isn't listed is refused.
type mcpKnownApp struct {
	name string
	// callbacks are matched exactly, except that an http callback without a port
	// accepts any port. Desktop apps pick a free one at each sign-in (RFC 8252 §7.3).
	callbacks []string
}

var mcpAnyPortCallbacks = []string{"http://localhost/callback", "http://127.0.0.1/callback"}

var mcpKnownApps = map[string]mcpKnownApp{
	"https://claude.ai/oauth/claude-code-client-metadata": {name: "Claude Code", callbacks: mcpAnyPortCallbacks},
	"https://chatgpt.com/oauth/codex/client.json":         {name: "Codex", callbacks: mcpAnyPortCallbacks},
	"https://pi.dev/oauth/client.json":                    {name: "Pi", callbacks: mcpAnyPortCallbacks},
	"https://nousresearch.github.io/hermes-agent/docs/oauth/client-metadata.json": {name: "Hermes Agent", callbacks: []string{
		"http://127.0.0.1:27890/callback", "http://localhost:27890/callback",
		"http://127.0.0.1:27891/callback", "http://localhost:27891/callback",
		"http://127.0.0.1:27892/callback", "http://localhost:27892/callback",
		"http://127.0.0.1:27893/callback", "http://localhost:27893/callback",
		"http://127.0.0.1:27894/callback", "http://localhost:27894/callback",
	}},
	"https://antigravity.google/oauth/client-metadata.json": {name: "Google Antigravity", callbacks: []string{"https://antigravity.google/oauth-callback"}},
}

func (a mcpKnownApp) allows(callback string) bool {
	u, ok := mcpOAuthURL(callback)
	if !ok {
		return false
	}
	for _, c := range a.callbacks {
		if callback == c || (u.Scheme == "http" && "http://"+strings.TrimSuffix(u.Host, ":"+u.Port())+u.Path == c) {
			return true
		}
	}
	return false
}
