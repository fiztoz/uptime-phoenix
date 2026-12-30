package services

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// Invalid requests are local failures. Never redirect to a caller-supplied URI
// or include a verifier, challenge or request value in an error.
var (
	ErrMCPOAuthRequest = errors.New("invalid MCP authorization request")
	ErrMCPOAuthGrant   = errors.New("invalid MCP authorization grant")
)

// MCPOAuthClient is a statically registered public client, not a Phoenix user.
// The consent label and callback come only from operator configuration.
type MCPOAuthClient struct {
	ID, Name, RedirectURI string
}

// MCPOAuthScope is the scope apps are told to ask for. An app never gets more by
// asking: its owner adds permissions on the consent page.
const MCPOAuthScope = "mcp:read"

// MCPOAuthPolicy snapshots the trusted registrations and the one MCP audience.
type MCPOAuthPolicy struct {
	resource  string
	clients   map[string]MCPOAuthClient
	knownApps bool
}

// NewMCPOAuthPolicy builds a policy from a trusted public origin.
// Request Host and forwarding headers must never supply this origin. Without any
// registration it accepts the apps Phoenix knows; next to registrations, they need
// WithKnownApps.
func NewMCPOAuthPolicy(publicOrigin string, clients []MCPOAuthClient) (*MCPOAuthPolicy, error) {
	origin, ok := mcpOAuthURL(publicOrigin)
	if !ok || (origin.Path != "" && origin.Path != "/") {
		return nil, errors.New("MCP OAuth requires a public origin")
	}
	p := &MCPOAuthPolicy{
		resource: strings.TrimSuffix(publicOrigin, "/") + "/api/mcp",
		clients:  make(map[string]MCPOAuthClient, len(clients)),

		knownApps: len(clients) == 0,
	}
	for i, client := range clients {
		_, duplicate := p.clients[client.ID]
		_, validURI := mcpOAuthURL(client.RedirectURI)
		if duplicate || !mcpClientID.MatchString(client.ID) || !validURI ||
			strings.TrimSpace(client.Name) == "" || len(client.Name) > 128 || !utf8.ValidString(client.Name) ||
			strings.IndexFunc(client.Name, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("invalid MCP OAuth client registration at index %d", i)
		}
		p.clients[client.ID] = client
	}
	return p, nil
}

// WithKnownApps also accepts the apps Phoenix knows, next to the registered ones.
func (p *MCPOAuthPolicy) WithKnownApps() *MCPOAuthPolicy {
	q := *p
	q.knownApps = true
	return &q
}

// KnownApps reports whether apps may identify themselves with a metadata document.
func (p *MCPOAuthPolicy) KnownApps() bool { return p.knownApps }

// client resolves the app and callback a request names, or nothing. The IDs of known
// apps are URLs, which a registration cannot use, so the two never overlap.
func (p *MCPOAuthPolicy) client(id, callback string) (MCPOAuthClient, bool) {
	if c, ok := p.clients[id]; ok && callback == c.RedirectURI {
		return c, true
	}
	if app, ok := mcpKnownApps[id]; ok && p.knownApps && app.allows(callback) {
		return MCPOAuthClient{ID: id, Name: app.name, RedirectURI: callback}, true
	}
	return MCPOAuthClient{}, false
}

func (p *MCPOAuthPolicy) origin() string {
	return strings.TrimSuffix(p.resource, "/api/mcp")
}

// Origin returns the issuer: the configured public origin, never a request's.
func (p *MCPOAuthPolicy) Origin() string { return p.origin() }

// Resource returns the one MCP audience every grant is bound to.
func (p *MCPOAuthPolicy) Resource() string { return p.resource }

var (
	mcpClientID = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,128}$`)
	// A stored grant may name a known app, whose ID is a URL.
	mcpStoredClientID = regexp.MustCompile(`^[!-~]{1,128}$`)
)

// Registration accepts only simple absolute HTTPS URLs, or fixed-port HTTP
// callbacks on this computer. Claude Code can only call back on localhost, so that
// name is accepted like the literal addresses: whoever could point it elsewhere still
// lacks the PKCE verifier. Never normalize an incoming redirect for comparison.
func mcpOAuthURL(raw string) (*url.URL, bool) {
	if len(raw) > 2048 || strings.ContainsAny(raw, "?#%\\ *") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") || u.String() != raw {
		return nil, false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, false
		}
	}
	loopback := u.Host == "127.0.0.1:"+u.Port() || u.Host == "[::1]:"+u.Port() || u.Host == "localhost:"+u.Port()
	return u, u.Scheme == "https" || (u.Scheme == "http" && loopback && u.Port() != "")
}

// MCPOAuthBinding is the immutable authorization-code binding. It holds no
// browser state, user identity, plaintext code, client secret or verifier.
type MCPOAuthBinding = domain.MCPOAuthBinding

// ValidateAuthorization checks protocol parameters before displaying consent.
// The caller must reject duplicate parameters and bind state to the browser
// transaction separately. A valid request is not user approval.
func (p *MCPOAuthPolicy) ValidateAuthorization(b MCPOAuthBinding, responseType, challengeMethod string) (MCPOAuthClient, error) {
	if responseType != "code" || challengeMethod != "S256" || b.Scope != MCPOAuthScope || !p.validBinding(b) {
		return MCPOAuthClient{}, ErrMCPOAuthRequest
	}
	client, _ := p.client(b.ClientID, b.RedirectURI)
	return client, nil
}

func (p *MCPOAuthPolicy) validBinding(b MCPOAuthBinding) bool {
	_, ok := p.client(b.ClientID, b.RedirectURI)
	_, known := domain.ParseMCPOAuthScope(b.Scope)
	return ok && known && b.Resource == p.resource && canonicalBase64URL32(b.CodeChallenge)
}

// Both S256 challenges and the random portion of our codes encode 32 bytes.
func canonicalBase64URL32(value string) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return false
	}
	digest, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(digest) == sha256.Size
}

// MCPOAuthExchange contains the client-supplied proof and exact target of a
// code exchange. The verifier is transient and must never be logged or stored.
type MCPOAuthExchange struct {
	ClientID, RedirectURI, Resource, Verifier string
}

// VerifyCodeBinding compares an exchange with the server-stored binding and
// current registration. Code lifetime, atomic consumption and live owner access
// are separate requirements; this check alone must never issue a credential.
func (p *MCPOAuthPolicy) VerifyCodeBinding(stored MCPOAuthBinding, req MCPOAuthExchange) error {
	if !p.validBinding(stored) || req.ClientID != stored.ClientID || req.RedirectURI != stored.RedirectURI ||
		req.Resource != stored.Resource || !pkceUnreserved.MatchString(req.Verifier) ||
		subtle.ConstantTimeCompare([]byte(s256CodeChallenge(req.Verifier)), []byte(stored.CodeChallenge)) != 1 {
		return ErrMCPOAuthGrant
	}
	return nil
}
