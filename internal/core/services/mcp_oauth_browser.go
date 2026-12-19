package services

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// MCPOAuthBrowserTTL limits the complete sign-in and review handoff.
const MCPOAuthBrowserTTL = 10 * time.Minute

// MCPOAuthBrowser carries an unapproved request through browser sign-in. It has
// no grant store and cannot mint credentials. Replicas share installation keys.
type MCPOAuthBrowser struct {
	policy    *MCPOAuthPolicy
	seal      cipher.AEAD
	reviewKey []byte
	now       func() time.Time
}

// NewMCPOAuthBrowser derives separate cookie and review keys, never using the
// signing secret directly as an encryption key. The browser requires HTTPS.
func NewMCPOAuthBrowser(policy *MCPOAuthPolicy, installationSecret string) (*MCPOAuthBrowser, error) {
	if policy == nil || !strings.HasPrefix(policy.resource, "https://") || len(installationSecret) < 32 {
		return nil, errors.New("MCP browser authorization requires HTTPS and a strong installation key")
	}
	derive := func(purpose string) []byte {
		mac := hmac.New(sha256.New, []byte(installationSecret))
		mac.Write([]byte("uptime-phoenix/mcp-oauth/browser/v1/" + purpose))
		return mac.Sum(nil)
	}
	block, err := aes.NewCipher(derive("cookie"))
	if err != nil {
		return nil, err
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &MCPOAuthBrowser{policy: policy, seal: seal, reviewKey: derive("review"), now: time.Now}, nil
}

// Origin returns the configured Phoenix origin, independent of request headers.
func (s *MCPOAuthBrowser) Origin() string {
	return strings.TrimSuffix(s.policy.resource, "/api/mcp")
}

// Keep client state opaque. The sealed request is not a consent decision.
type mcpBrowserRequest struct {
	IssuedAt     int64  `json:"issued_at"`
	ClientID     string `json:"client_id"`
	Registration string `json:"registration"`
	Challenge    string `json:"challenge"`
	Scope        string `json:"scope"`
	State        []byte `json:"state"` // bounded base64, even for HTML-sensitive bytes
}

// Pin the exact trusted label and callback without copying a potentially
// 2 KiB URL into a cookie. None of these validated fields can contain NUL.
func browserRegistration(client MCPOAuthClient) string {
	sum := sha256.Sum256([]byte(client.ID + "\x00" + client.Name + "\x00" + client.RedirectURI))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const maxMCPBrowserCookie = 3800

// Begin validates the entire request before creating a randomized browser
// handoff. Bind the ciphertext to the exact configured audience.
func (s *MCPOAuthBrowser) Begin(b MCPOAuthBinding, responseType, method, state string) (string, error) {
	client, err := s.policy.ValidateAuthorization(b, responseType, method)
	if err != nil || len(state) == 0 || len(state) > 512 || strings.IndexFunc(state, func(r rune) bool { return r < 0x20 || r > 0x7e }) >= 0 {
		return "", ErrMCPOAuthRequest
	}
	payload, err := json.Marshal(mcpBrowserRequest{
		IssuedAt: s.now().Unix(), ClientID: client.ID, Registration: browserRegistration(client),
		Challenge: b.CodeChallenge, Scope: b.Scope, State: []byte(state),
	})
	if err != nil {
		return "", err
	}
	sealed := s.seal.Seal(nil, nil, payload, []byte(s.policy.resource))
	encoded := base64.RawURLEncoding.EncodeToString(sealed)
	if len(encoded) > maxMCPBrowserCookie {
		return "", ErrMCPOAuthRequest
	}
	return encoded, nil
}

func (s *MCPOAuthBrowser) open(cookie string) (mcpBrowserRequest, error) {
	if len(cookie) == 0 || len(cookie) > maxMCPBrowserCookie {
		return mcpBrowserRequest{}, ErrMCPOAuthRequest
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(cookie)
	if err != nil || base64.RawURLEncoding.EncodeToString(sealed) != cookie {
		return mcpBrowserRequest{}, ErrMCPOAuthRequest
	}
	payload, err := s.seal.Open(nil, nil, sealed, []byte(s.policy.resource))
	if err != nil {
		return mcpBrowserRequest{}, ErrMCPOAuthRequest
	}
	var req mcpBrowserRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return mcpBrowserRequest{}, ErrMCPOAuthRequest
	}
	now := s.now().Unix()
	client := s.policy.clients[req.ClientID]
	b := MCPOAuthBinding{
		ClientID: req.ClientID, RedirectURI: client.RedirectURI, Resource: s.policy.resource,
		Scope: req.Scope, CodeChallenge: req.Challenge,
	}
	if req.IssuedAt > now || now-req.IssuedAt >= int64(MCPOAuthBrowserTTL/time.Second) ||
		!s.policy.validBinding(b) || browserRegistration(client) != req.Registration {
		return mcpBrowserRequest{}, ErrMCPOAuthRequest
	}
	return req, nil
}

// MCPOAuthReview contains only facts for the consent screen. The ID correlates
// the displayed request with a particular browser session, not authorization.
type MCPOAuthReview struct {
	ID, ClientID, Name, RedirectURI, Resource, Scope string
}

// Review binds the exact cookie to the verified Phoenix session and subject.
// The browser must never supply the user ID. A later decision must atomically
// consume the transaction; neither this ID nor possession of a cookie approves it.
func (s *MCPOAuthBrowser) Review(cookie string, userID int64, session string) (MCPOAuthReview, error) {
	if userID <= 0 || session == "" {
		return MCPOAuthReview{}, ErrMCPOAuthRequest
	}
	req, err := s.open(cookie)
	if err != nil {
		return MCPOAuthReview{}, err
	}
	mac := hmac.New(sha256.New, s.reviewKey)
	mac.Write([]byte(strconv.FormatInt(userID, 10) + "\x00" + cookie + "\x00" + session))
	client := s.policy.clients[req.ClientID]
	return MCPOAuthReview{
		ID: base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), ClientID: client.ID, Name: client.Name,
		RedirectURI: client.RedirectURI, Resource: s.policy.resource, Scope: req.Scope,
	}, nil
}
