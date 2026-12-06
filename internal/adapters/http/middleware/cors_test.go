package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// corsTestServer builds a one-route echo app behind the CORS middleware.
func corsTestServer(cfg CORSConfig) *echo.Echo {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	e.Use(CORS(cfg))
	e.GET("/", func(c echo.Context) error { return c.NoContent(http.StatusOK) })
	return e
}

// TestCORS_SecureConfigEmitsNoCORSHeaders asserts the deny-by-default effect:
// with SecureCORSConfig no Access-Control-Allow-Origin grant is ever emitted,
// for simple requests or preflights, while same-origin traffic still serves.
func TestCORS_SecureConfigEmitsNoCORSHeaders(t *testing.T) {
	e := corsTestServer(SecureCORSConfig())

	// Simple cross-origin request: request succeeds (server-side CORS is a
	// browser grant, not a firewall) but carries no grant header.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(echo.HeaderOrigin, "https://evil.example.net")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET / = %d; want 200 (deny-by-default must not break same-origin serving)", rec.Code)
	}
	if got := rec.Header().Get(echo.HeaderAccessControlAllowOrigin); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q; want no header at all", got)
	}

	// Preflight: no grant either.
	pre := httptest.NewRequest(http.MethodOptions, "/", nil)
	pre.Header.Set(echo.HeaderOrigin, "https://evil.example.net")
	pre.Header.Set(echo.HeaderAccessControlRequestMethod, http.MethodGet)
	preRec := httptest.NewRecorder()
	e.ServeHTTP(preRec, pre)
	if got := preRec.Header().Get(echo.HeaderAccessControlAllowOrigin); got != "" {
		t.Errorf("preflight Access-Control-Allow-Origin = %q; want no header at all", got)
	}
}

// TestCORS_DefaultConfigAllowsAnyOrigin documents the permissive dev default
// this middleware ships when explicitly asked for it.
func TestCORS_DefaultConfigAllowsAnyOrigin(t *testing.T) {
	e := corsTestServer(DefaultCORSConfig())

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(echo.HeaderOrigin, "https://anywhere.example.net")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if got := rec.Header().Get(echo.HeaderAccessControlAllowOrigin); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q; want *", got)
	}

	preflight := httptest.NewRequest(http.MethodOptions, "/", nil)
	preflight.Header.Set(echo.HeaderOrigin, "https://anywhere.example.net")
	preflight.Header.Set(echo.HeaderAccessControlRequestMethod, http.MethodPost)
	preflight.Header.Set(echo.HeaderAccessControlRequestHeaders, "X-Factor-Management-Ticket")
	preflightRec := httptest.NewRecorder()
	e.ServeHTTP(preflightRec, preflight)
	if got := preflightRec.Header().Get(echo.HeaderAccessControlAllowHeaders); !strings.Contains(got, "X-Factor-Management-Ticket") {
		t.Errorf("Access-Control-Allow-Headers = %q; want factor-management header", got)
	}
}

// TestCORS_ExplicitAllowlistGrantsListedOriginOnly asserts the production
// override path: a configured origin is granted, an unlisted one is not.
func TestCORS_ExplicitAllowlistGrantsListedOriginOnly(t *testing.T) {
	cfg := DefaultCORSConfig()
	cfg.AllowOrigins = []string{"https://ok.example.com"}
	e := corsTestServer(cfg)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(echo.HeaderOrigin, "https://ok.example.com")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if got := rec.Header().Get(echo.HeaderAccessControlAllowOrigin); got != "https://ok.example.com" {
		t.Errorf("allowed origin grant = %q; want https://ok.example.com", got)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(echo.HeaderOrigin, "https://evil.example.net")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if got := rec.Header().Get(echo.HeaderAccessControlAllowOrigin); got != "" {
		t.Errorf("unlisted origin grant = %q; want no header", got)
	}
}

func TestCORS_ReceiverBackchannelHasNoBrowserGrant(t *testing.T) {
	e := corsTestServer(DefaultCORSConfig())
	for _, method := range []string{http.MethodOptions, http.MethodPost} {
		r := httptest.NewRequest(method, "/api/internal/extension-launch/v1/redeem", nil)
		r.Header.Set("Origin", "https://phoenix.example")
		r.Header.Set("Access-Control-Request-Method", "POST")
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("browser CORS grant on receiver backchannel")
		}
	}
}
