package handlers_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type launchStoreStub struct{ err error }

func (s *launchStoreStub) IssueLaunchTicket(context.Context, string, string, string, int64) error {
	return s.err
}
func (s *launchStoreStub) RedeemLaunchTicket(context.Context, string, string, string) (int64, error) {
	return 42, s.err
}

func TestExtensionTicketHTTP(t *testing.T) {
	const origin = "https://phoenix.example"
	const raw = `[{"id":"kafka","title":"Kafka","path":"/kafka","launchMode":"ticket-v1"}]`
	secret := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("r", 32)))
	value := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("t", 32)))
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "kafka"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kafka", "current"), []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	trusted := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	store := &launchStoreStub{}
	h := handlers.NewExtensionHandlers(raw, nil)
	if ok, err := h.ConfigureTicketLaunches(raw, origin, dir, store, trusted); !ok || err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ label, mode, base, url string }{
		{"unknown mode", "future", "/kafka", origin}, {"unclean ticket path", "ticket-v1", "/kafka/", origin},
		{"reserved", "ticket-v1", "/api/back", origin}, {"requires HTTPS", "ticket-v1", "/kafka", "http://phoenix.example"},
		{"origin only", "ticket-v1", "/kafka", origin + "/prefix"},
	} {
		t.Run(c.label, func(t *testing.T) {
			bad := strings.NewReplacer("ticket-v1", c.mode, "/kafka", c.base).Replace(raw)
			if _, err := handlers.NewExtensionHandlers(bad, nil).ConfigureTicketLaunches(bad, c.url, dir, store, trusted); err == nil {
				t.Fatal("invalid registration accepted")
			}
		})
	}
	e := echo.New()
	e.Use(middleware.SecurityHeaders(middleware.SecurityHeadersConfig{Production: true}))
	e.POST("/api/extensions/:id/launch-ticket", func(c echo.Context) error {
		if c.Request().Header.Get("X-Test-User") == "yes" {
			c.Set(handlers.ContextUserIDKey, int64(42))
		}
		return h.IssueTicket(c)
	})
	e.POST("/api/internal/extension-launch/v1/redeem", h.RedeemTicket)
	redeem := "/api/internal/extension-launch/v1/redeem"
	issue := "/api/extensions/kafka/launch-ticket"
	body := `{"ticket":"` + value + `"}`
	run := func(path, body string, headers map[string]string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1133"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, r)
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("unexpected response: status %d, want %d; headers %v", rec.Code, want, rec.Header())
		}
		return rec
	}
	auth := map[string]string{"Authorization": "Bearer " + secret}
	member := map[string]string{"Origin": origin, "X-Test-User": "yes"}
	issued := run(issue, "", member, 200)
	var launch struct{ Ticket, Action string }
	if err := json.Unmarshal(issued.Body.Bytes(), &launch); err != nil || len(launch.Ticket) != 43 || launch.Action != "/kafka/session" {
		t.Fatal("invalid issuance response")
	}
	run(issue, "", map[string]string{"Origin": origin}, 401)
	run(issue, "", map[string]string{"Origin": "null", "X-Test-User": "yes"}, 403)
	run(issue+"?unrelated=1", "", member, 403)
	store.err = domain.ErrUnauthorized
	run(issue, "", member, 403)
	store.err = errors.New("store unavailable")
	run(issue, "", member, 503)
	run(redeem, body, auth, 503)
	store.err = ports.ErrNotFound
	run(redeem, body, auth, 400)
	store.err = nil
	claims := run(redeem, body, auth, 200)
	var got struct {
		Aud, Sub, Scope string
		TTL             int `json:"session_ttl_seconds"`
	}
	if err := json.Unmarshal(claims.Body.Bytes(), &got); err != nil || got.Aud != "kafka" || got.Sub != "42" || got.Scope != "dashboard:read" || got.TTL != 300 {
		t.Fatal("invalid dashboard claims")
	}
	run(redeem, body, nil, 401)
	run(redeem, body, map[string]string{"Origin": origin, "Authorization": "Bearer " + secret}, 403)
	run(redeem, body, map[string]string{"Content-Type": "text/plain", "Authorization": "Bearer " + secret}, 415)
	for _, bad := range []string{`{}`, `{"ticket":""}`, `{"ticket":"bad"}`, body + body, `{"x":true}`, strings.TrimSuffix(body, "}") + `,"ticket":"duplicate"}`, body + strings.Repeat(" ", 600)} {
		run(redeem, bad, auth, 400)
	}
}
