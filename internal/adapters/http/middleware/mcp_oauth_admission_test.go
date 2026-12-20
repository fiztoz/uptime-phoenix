package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestMCPOAuthTokenAdmission(t *testing.T) {
	e := echo.New()
	// The production router derives the client IP from the direct peer unless
	// a trusted proxy is configured; do the same here so headers cannot pick it.
	e.IPExtractor = echo.ExtractIPDirect()
	handled := 0
	e.POST("/oauth/token", func(c echo.Context) error {
		handled++
		return c.NoContent(http.StatusBadRequest)
	}, MCPOAuthTokenAdmission(""))

	send := func(peer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("grant_type=x"))
		r.RemoteAddr = peer + ":5000"
		r.Header.Set("X-Forwarded-For", "203.0.113.99")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}

	// Failed requests spend the budget too: guessing is what this bounds.
	for i := range MCPOAuthTokenAttempts {
		if w := send("198.51.100.1"); w.Code != http.StatusBadRequest {
			t.Fatalf("request %d: status %d before the budget ran out", i+1, w.Code)
		}
	}
	w := send("198.51.100.1")
	var body map[string]string
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body) != 1 || body["error"] != "temporarily_unavailable" {
		t.Fatalf("over budget: status %d, Cache-Control %q, body %q", w.Code, w.Header().Get("Cache-Control"), w.Body.String())
	}
	if handled != MCPOAuthTokenAttempts {
		t.Fatalf("handler ran %d times, want %d", handled, MCPOAuthTokenAttempts)
	}
	// A forwarded header from an untrusted peer does not move the budget, and
	// another client keeps its own.
	if w := send("198.51.100.2"); w.Code != http.StatusBadRequest {
		t.Fatalf("separate client: status %d", w.Code)
	}
}

// The authorization endpoint has its own budget: exhausting one leaves the
// other untouched, so a browser flood cannot lock clients out of refresh.
func TestMCPOAuthAuthorizeAdmission(t *testing.T) {
	e := echo.New()
	e.IPExtractor = echo.ExtractIPDirect()
	e.GET("/oauth/authorize", func(c echo.Context) error { return c.NoContent(http.StatusSeeOther) }, MCPOAuthAuthorizeAdmission(""))
	e.POST("/oauth/token", func(c echo.Context) error { return c.NoContent(http.StatusBadRequest) }, MCPOAuthTokenAdmission(""))
	send := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = "198.51.100.7:5000"
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}
	for i := range MCPOAuthAuthorizeAttempts {
		if w := send(http.MethodGet, "/oauth/authorize"); w.Code != http.StatusSeeOther {
			t.Fatalf("request %d: status %d before the budget ran out", i+1, w.Code)
		}
	}
	w := send(http.MethodGet, "/oauth/authorize")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("over budget: status %d, headers %v", w.Code, w.Header())
	}
	if w := send(http.MethodPost, "/oauth/token"); w.Code != http.StatusBadRequest {
		t.Fatalf("token budget spent by authorize: status %d", w.Code)
	}
}
