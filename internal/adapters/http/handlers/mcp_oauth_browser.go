package handlers

import (
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const mcpRequestCookie = "__Host-phoenix_mcp_request"

// MCPOAuthBrowserHandlers handles the browser portion of the code flow.
// NewRouter mounts it only with the rest of the OAuth runtime.
type MCPOAuthBrowserHandlers struct {
	browser *services.MCPOAuthBrowser
	trusted []netip.Prefix
}

// NewMCPOAuthBrowserHandlers binds a trusted HTTPS origin and the proxy allowlist.
func NewMCPOAuthBrowserHandlers(browser *services.MCPOAuthBrowser, trusted []netip.Prefix) *MCPOAuthBrowserHandlers {
	return &MCPOAuthBrowserHandlers{browser: browser, trusted: append([]netip.Prefix(nil), trusted...)}
}

func (h *MCPOAuthBrowserHandlers) secure(c echo.Context) bool {
	headers := c.Response().Header()
	headers.Set("Cache-Control", "no-store")
	headers.Set("Referrer-Policy", "no-referrer")
	headers.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	r := c.Request()
	return trustedHTTPS(r, h.trusted) && "https://"+r.Host == h.browser.Origin()
}

// Begin accepts exactly the eight singleton fields of the initial public-client
// profile. Parse the raw query: URL.Query silently discards malformed fields.
func (h *MCPOAuthBrowserHandlers) Begin(c echo.Context) error {
	if !h.secure(c) {
		return c.NoContent(http.StatusForbidden)
	}
	r := c.Request()
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.URL.RawQuery) > 8192 {
		return c.NoContent(http.StatusBadRequest)
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 8 {
		return c.NoContent(http.StatusBadRequest)
	}
	for _, name := range []string{"client_id", "redirect_uri", "resource", "scope", "code_challenge", "response_type", "code_challenge_method", "state"} {
		if len(q[name]) != 1 {
			return c.NoContent(http.StatusBadRequest)
		}
	}
	binding := services.MCPOAuthBinding{ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"),
		Resource: q.Get("resource"), Scope: q.Get("scope"), CodeChallenge: q.Get("code_challenge")}
	handoff, err := h.browser.Begin(binding, q.Get("response_type"), q.Get("code_challenge_method"), q.Get("state"))
	if err != nil {
		return c.NoContent(http.StatusBadRequest)
	}
	c.SetCookie(&http.Cookie{Name: mcpRequestCookie, Value: handoff, Path: "/", Secure: true, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int(services.MCPOAuthBrowserTTL / time.Second)})
	return c.Redirect(http.StatusSeeOther, "/oauth/consent")
}

type mcpConsentView struct {
	ReviewID    string `json:"review_id"`
	UserID      int64  `json:"user_id"`
	ClientID    string `json:"client_id"`
	ClientName  string `json:"client_name"`
	RedirectURI string `json:"redirect_uri"`
	Resource    string `json:"resource"`
	Scope       string `json:"scope"`
	ExpiresIn   int64  `json:"expires_in"`
	// Options are the scopes this account may add to read-only access.
	Options []string `json:"options"`
}

// Both review and decision require session-only AuthMiddleware. Neither
// accepts authorization parameters or account selection via the query.
func (h *MCPOAuthBrowserHandlers) withSession(c echo.Context, next func(string, int64, string) error) error {
	if !h.secure(c) {
		return c.NoContent(http.StatusForbidden)
	}
	r := c.Request()
	if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != h.browser.Origin() {
		return c.NoContent(http.StatusForbidden)
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" {
		return c.NoContent(http.StatusBadRequest)
	}
	uid, ok := userIDFromContext(c)
	kind, session, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || uid <= 0 || c.Get(ContextAPIKeyKey) != nil || len(r.Header.Values("Authorization")) != 1 || !found || !strings.EqualFold(kind, "Bearer") {
		return c.NoContent(http.StatusUnauthorized)
	}
	cookies := r.CookiesNamed(mcpRequestCookie)
	if len(cookies) != 1 {
		return c.NoContent(http.StatusBadRequest)
	}
	return next(cookies[0].Value, uid, strings.TrimSpace(session))
}

// Review accepts no replacement parameters from the SPA and never returns
// the client state or PKCE challenge.
func (h *MCPOAuthBrowserHandlers) Review(c echo.Context) error {
	return h.withSession(c, func(cookie string, uid int64, session string) error {
		if c.Request().ContentLength != 0 {
			return c.NoContent(http.StatusBadRequest)
		}
		review, err := h.browser.Review(c.Request().Context(), cookie, uid, session)
		if errors.Is(err, services.ErrMCPOAuthRequest) {
			return c.NoContent(http.StatusBadRequest)
		}
		if err != nil {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		options := []string{}
		if review.Offered.Regional {
			options = append(options, domain.RegionalReadScope)
		}
		if review.Offered.Write {
			options = append(options, "mcp")
		}
		return c.JSON(http.StatusOK, mcpConsentView{ReviewID: review.ID, UserID: uid, ClientID: review.ClientID,
			ClientName: review.Name, RedirectURI: review.RedirectURI, Resource: review.Resource, Scope: review.Scope,
			ExpiresIn: review.ExpiresIn, Options: options})
	})
}
