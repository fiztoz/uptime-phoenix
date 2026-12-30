package services

import (
	"context"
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

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// MCPOAuthBrowserTTL limits the complete sign-in and review handoff.
const MCPOAuthBrowserTTL = domain.MCPOAuthRequestLifetimeSeconds * time.Second

// MCPOAuthBrowser carries an unapproved request through sign-in and review.
// Only an explicit, session-bound choice may consume the original request.
type MCPOAuthBrowser struct {
	decisions ports.MCPOAuthDecisionStore
	policy    *MCPOAuthPolicy
	seal      cipher.AEAD
	reviewKey []byte
	now       func() time.Time
	owners    mcpOAuthOwners
}

type mcpOAuthOwners interface {
	IsAdmin(ctx context.Context, userID int64) (bool, error)
}

// SetOwners lets administrators add permissions to an app on the consent page.
// Without it every app is read-only.
func (s *MCPOAuthBrowser) SetOwners(owners mcpOAuthOwners) { s.owners = owners }

// NewMCPOAuthBrowser derives separate cookie and review keys, never using the
// signing secret directly as an encryption key. The browser requires HTTPS.
func NewMCPOAuthBrowser(policy *MCPOAuthPolicy, installationSecret string, decisions ports.MCPOAuthDecisionStore) (*MCPOAuthBrowser, error) {
	if decisions == nil {
		return nil, errors.New("MCP browser authorization requires a decision store")
	}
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
	return &MCPOAuthBrowser{policy: policy, decisions: decisions, seal: seal, reviewKey: derive("review"), now: time.Now}, nil
}

// Origin returns the configured Phoenix origin, independent of request headers.
func (s *MCPOAuthBrowser) Origin() string {
	return s.policy.origin()
}

// Keep client state opaque. The sealed request is not a consent decision.
type mcpBrowserRequest struct {
	IssuedAt     int64  `json:"issued_at"`
	ClientID     string `json:"client_id"`
	Registration string `json:"registration"`
	Challenge    string `json:"challenge"`
	Scope        string `json:"scope"`
	State        []byte `json:"state"` // bounded base64, even for HTML-sensitive bytes
	// Callback is set only for a known app, which picks its port at each sign-in.
	Callback string `json:"callback,omitempty"`
}

// Pin the exact trusted label and callback without copying a registered,
// potentially 2 KiB URL into a cookie. None of these validated fields can contain NUL.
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
	req := mcpBrowserRequest{
		IssuedAt: s.now().Unix(), ClientID: client.ID, Registration: browserRegistration(client),
		Challenge: b.CodeChallenge, Scope: b.Scope, State: []byte(state),
	}
	if _, registered := s.policy.clients[client.ID]; !registered {
		req.Callback = client.RedirectURI
	}
	payload, err := json.Marshal(req)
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
	binding := s.binding(req)
	client, _ := s.policy.client(binding.ClientID, binding.RedirectURI)
	if req.IssuedAt > now || now-req.IssuedAt >= domain.MCPOAuthRequestLifetimeSeconds ||
		!s.policy.validBinding(binding) || browserRegistration(client) != req.Registration {
		return mcpBrowserRequest{}, ErrMCPOAuthRequest
	}
	return req, nil
}

func (s *MCPOAuthBrowser) binding(req mcpBrowserRequest) MCPOAuthBinding {
	callback := req.Callback
	if client, registered := s.policy.clients[req.ClientID]; registered {
		callback = client.RedirectURI
	}
	return MCPOAuthBinding{
		ClientID: req.ClientID, RedirectURI: callback,
		Resource: s.policy.resource, Scope: req.Scope, CodeChallenge: req.Challenge,
	}
}

func (s *MCPOAuthBrowser) reviewID(cookie string, userID int64, session string) string {
	mac := hmac.New(sha256.New, s.reviewKey)
	mac.Write([]byte(strconv.FormatInt(userID, 10) + "\x00" + cookie + "\x00" + session))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// MCPOAuthReview contains only facts for the consent screen. The ID correlates
// the displayed request with a particular browser session, not authorization.
// ExpiresIn is the request's remaining lifetime in whole seconds (at least 1),
// relative so the browser can count down without trusting its own clock.
type MCPOAuthReview struct {
	ID, ClientID, Name, RedirectURI, Resource, Scope string
	ExpiresIn                                        int64
	// Offered is what this account may add to read-only access.
	Offered domain.MCPOAuthPermissions
}

// Review binds the exact cookie to the verified Phoenix session and subject.
// Neither this ID nor possession of a cookie approves the request.
func (s *MCPOAuthBrowser) Review(ctx context.Context, cookie string, userID int64, session string) (MCPOAuthReview, error) {
	if userID <= 0 || session == "" {
		return MCPOAuthReview{}, ErrMCPOAuthRequest
	}
	req, err := s.open(cookie)
	if err != nil {
		return MCPOAuthReview{}, err
	}
	left := domain.MCPOAuthRequestLifetimeSeconds - (s.now().Unix() - req.IssuedAt)
	if left <= 0 {
		return MCPOAuthReview{}, ErrMCPOAuthRequest
	}
	offered, err := s.offered(ctx, userID)
	if err != nil {
		return MCPOAuthReview{}, err
	}
	binding := s.binding(req)
	client, _ := s.policy.client(binding.ClientID, binding.RedirectURI)
	return MCPOAuthReview{
		ID: s.reviewID(cookie, userID, session), ClientID: client.ID, Name: client.Name,
		RedirectURI: client.RedirectURI, Resource: s.policy.resource, Scope: req.Scope,
		ExpiresIn: left, Offered: offered,
	}, nil
}
