package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type mcpDecisionView struct {
	RedirectURI string `json:"redirect_uri"`
}

// Decide accepts the authenticated SPA's explicit decision. Return the callback
// as JSON, never a redirect that a credentialed fetch could follow automatically.
func (h *MCPOAuthBrowserHandlers) Decide(c echo.Context) error {
	return h.withSession(c, func(cookie string, uid int64, session string) error {
		r := c.Request()
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
			return c.NoContent(http.StatusUnsupportedMediaType)
		}
		choice, ok := decodeMCPChoice(http.MaxBytesReader(c.Response(), r.Body, 512))
		if !ok {
			return c.NoContent(http.StatusBadRequest)
		}
		callback, err := h.browser.Decide(r.Context(), cookie, uid, session, choice)
		if errors.Is(err, services.ErrMCPOAuthRequest) {
			return c.NoContent(http.StatusBadRequest)
		}
		if err != nil {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		// Database consumption, not cookie deletion, enforces one use.
		c.SetCookie(&http.Cookie{Name: mcpRequestCookie, Path: "/", Secure: true,
			HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
		return c.JSON(http.StatusOK, mcpDecisionView{RedirectURI: callback})
	})
}

// Decode exactly two distinct string fields. Ordinary struct decoding accepts
// case-insensitive names and lets a second decision supersede the first.
func decodeMCPChoice(body io.Reader) (services.MCPOAuthChoice, bool) {
	var choice services.MCPOAuthChoice
	d := json.NewDecoder(body)
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return choice, false
	}
	for range 2 {
		name, err := d.Token()
		if err != nil {
			return choice, false
		}
		value, err := d.Token()
		text, ok := value.(string)
		if err != nil || !ok || text == "" {
			return choice, false
		}
		switch name {
		case "review_id":
			choice.ReviewID = text
		case "decision":
			choice.Decision = text
		default:
			return choice, false
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return choice, false
	}
	_, err := d.Token()
	return choice, errors.Is(err, io.EOF) && choice.ReviewID != "" && choice.Decision != ""
}
