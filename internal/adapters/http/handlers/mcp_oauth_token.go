package handlers

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// Token requests are small: two 37-byte credentials, a 43–128 byte verifier,
// a client ID and two URLs. Anything larger is not a request we accept.
const (
	mcpTokenMaxBody   = 4096
	mcpTokenMaxParams = 16
)

// MCPOAuthTokenHandlers is the token endpoint for pre-registered public MCP
// clients: authorization_code with S256 PKCE, and refresh_token rotation.
// NewRouter mounts it only with the rest of the OAuth runtime, behind
// middleware.MCPOAuthTokenAdmission, never session or API-key auth.
type MCPOAuthTokenHandlers struct {
	codes   *services.MCPOAuthCodes
	trusted []netip.Prefix
}

// NewMCPOAuthTokenHandlers snapshots the trusted TLS termination peers.
func NewMCPOAuthTokenHandlers(codes *services.MCPOAuthCodes, trusted []netip.Prefix) *MCPOAuthTokenHandlers {
	return &MCPOAuthTokenHandlers{codes: codes, trusted: append([]netip.Prefix(nil), trusted...)}
}

type mcpTokenView struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

type mcpTokenErrorView struct {
	Error string `json:"error"`
}

// RFC 6749 §5.2 codes only, never a description: a reason can confirm which
// part of a guessed credential was right.
func mcpTokenError(c echo.Context, status int, code string) error {
	return c.JSON(status, mcpTokenErrorView{Error: code})
}

// mcpTokenForm parses one application/x-www-form-urlencoded body strictly.
// Every parameter appears at most once (RFC 6749 §3.2), including after
// percent-decoding its name. Unrecognized parameters are ignored as RFC 6749
// requires, but their number is bounded.
func mcpTokenForm(r *http.Request) (url.Values, bool) {
	if r.URL.RawQuery != "" || len(r.Header.Values(echo.HeaderContentType)) != 1 {
		return nil, false
	}
	if enc := r.Header.Values("Content-Encoding"); len(enc) > 1 || (len(enc) == 1 && !strings.EqualFold(enc[0], "identity")) {
		return nil, false
	}
	media, params, err := mime.ParseMediaType(r.Header.Get(echo.HeaderContentType))
	if err != nil || media != echo.MIMEApplicationForm {
		return nil, false
	}
	for name, value := range params {
		if name != "charset" || !strings.EqualFold(value, "utf-8") {
			return nil, false
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, mcpTokenMaxBody+1))
	if err != nil || len(body) > mcpTokenMaxBody {
		return nil, false
	}
	values, err := url.ParseQuery(string(body))
	if err != nil || len(values) > mcpTokenMaxParams {
		return nil, false
	}
	for _, v := range values {
		if len(v) != 1 {
			return nil, false
		}
	}
	return values, true
}

// Token exchanges a code or rotates a refresh token. The response carries
// credentials only after the storage transaction commits, and it is never
// cached. Replaying a spent code or refresh token revokes that grant; a
// client must not retry a request whose answer it did not receive.
func (h *MCPOAuthTokenHandlers) Token(c echo.Context) error {
	header := c.Response().Header()
	header.Set("Cache-Control", "no-store")
	header.Set("Pragma", "no-cache")
	r := c.Request()
	if !trustedHTTPS(r, h.trusted) || "https://"+r.Host != h.codes.Origin() {
		return c.NoContent(http.StatusForbidden)
	}
	// Public clients do not authenticate. A second mechanism is invalid_request.
	if len(r.Header.Values(echo.HeaderAuthorization)) != 0 {
		return mcpTokenError(c, http.StatusBadRequest, "invalid_request")
	}
	form, ok := mcpTokenForm(r)
	if !ok || form.Has("client_secret") || form.Has("client_assertion") || form.Has("client_assertion_type") {
		return mcpTokenError(c, http.StatusBadRequest, "invalid_request")
	}
	// RFC 6749 §3.1: a parameter sent without a value is treated as omitted.
	required := func(names ...string) bool {
		for _, name := range names {
			if form.Get(name) == "" {
				return false
			}
		}
		return true
	}

	var (
		tokens services.MCPOAuthTokens
		err    error
	)
	switch form.Get("grant_type") {
	case "authorization_code":
		if !required("code", "redirect_uri", "client_id", "code_verifier", "resource") {
			return mcpTokenError(c, http.StatusBadRequest, "invalid_request")
		}
		tokens, err = h.codes.Exchange(r.Context(), form.Get("code"), services.MCPOAuthExchange{
			ClientID: form.Get("client_id"), RedirectURI: form.Get("redirect_uri"),
			Resource: form.Get("resource"), Verifier: form.Get("code_verifier"),
		})
	case "refresh_token":
		if !required("refresh_token", "client_id", "resource") {
			return mcpTokenError(c, http.StatusBadRequest, "invalid_request")
		}
		tokens, err = h.codes.Refresh(r.Context(), form.Get("refresh_token"), services.MCPOAuthRefreshRequest{
			ClientID: form.Get("client_id"), Resource: form.Get("resource"), Scope: form.Get("scope"),
		})
	case "":
		return mcpTokenError(c, http.StatusBadRequest, "invalid_request")
	default:
		return mcpTokenError(c, http.StatusBadRequest, "unsupported_grant_type")
	}

	var limited *domain.MCPOAuthRefreshLimit
	switch {
	case err == nil:
		// expires_in is omitted: access lasts at most ten minutes and may end
		// sooner at the grant's deadline, which this response does not know. The
		// scope is what the owner chose, so an app that asked for something else
		// must be told (RFC 6749 §5.1).
		return c.JSON(http.StatusOK, mcpTokenView{AccessToken: tokens.Access, TokenType: "Bearer", RefreshToken: tokens.Refresh, Scope: tokens.Scope})
	case errors.Is(err, services.ErrMCPOAuthGrant):
		return mcpTokenError(c, http.StatusBadRequest, "invalid_grant")
	case errors.As(err, &limited):
		// The presented refresh token is still current; it works after the delay.
		header.Set("Retry-After", strconv.FormatInt(max(limited.RetryAfterSeconds, 1), 10))
		return mcpTokenError(c, http.StatusTooManyRequests, "temporarily_unavailable")
	default:
		return mcpTokenError(c, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}
