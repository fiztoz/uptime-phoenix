package http_test

import (
	"context"
	"embed"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type accessPageRepo struct {
	ports.StatusPageRepository
	page *domain.StatusPage
}

func (r accessPageRepo) GetBySlug(context.Context, string) (*domain.StatusPage, error) {
	return r.page, nil
}

type accessIncidentRepo struct{ ports.IncidentRepository }

func (accessIncidentRepo) ListByStatusPage(context.Context, int64) ([]*domain.Incident, error) {
	return nil, nil
}

type accessFeedToken struct{}

func (accessFeedToken) Issue(int64, string) (string, error) { return "feed-token", nil }
func (accessFeedToken) Verify(token string, _ int64, _ string) error {
	if token != "feed-token" {
		return domain.ErrUnauthorized
	}
	return nil
}

func TestStatusPageAccessCodeBudgetCoversEveryRoute(t *testing.T) {
	hasher := auth.NewPasswordHasherWithCost(bcrypt.MinCost)
	hash, err := hasher.Hash("page-code")
	if err != nil {
		t.Fatal(err)
	}
	pages := accessPageRepo{page: &domain.StatusPage{ID: 1, Slug: "gate", Title: "Gate", Published: true, PasswordHash: hash}}
	incidents := accessIncidentRepo{}
	feeds := services.NewFeedService(pages, incidents, nil, nil, hasher, "")
	feeds.SetFeedTokenCodec(accessFeedToken{})
	users := memory.NewUserRepo()
	authSvc := services.NewAuthService(users, nil, auth.NewJWTAuthenticator(strings.Repeat("status-access-test-key-", 2), 1, users), nil)
	router := httppkg.NewRouter(
		handlers.NewHealthHandlers(func() bool { return true }), nil, nil, nil, nil,
		nil, handlers.NewStatusPageHandlers(services.NewStatusPageService(pages, incidents, nil, nil, nil, nil, hasher)), handlers.NewFeedHandlers(feeds), nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		authSvc, nil, nil, nil, embed.FS{}, httppkg.RouterOptions{}, nil, "")

	feed := func(path, code, ip string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if code != "" {
			req.Header.Set("X-Access-Code", code)
		}
		req.RemoteAddr = ip + ":40000"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	verify := func(code, ip string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/status/gate/verify-access", strings.NewReader(`{"access_code":"`+code+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = ip + ":40000"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}

	const ip, otherIP = "198.51.100.30", "198.51.100.31"
	for i, attempt := range []func() int{
		func() int { return feed("/api/status/gate/feed.xml", "wrong", ip) },
		func() int { return feed("/api/status/gate/calendar.ics", "wrong", ip) },
		func() int { return verify("wrong", ip) },
		func() int { return feed("/api/status/gate/feed.xml", "wrong", ip) },
		func() int { return feed("/api/status/GATE/feed.xml", "wrong", ip) },
	} {
		if got := attempt(); got != http.StatusForbidden {
			t.Fatalf("attempt %d = %d, want 403", i+1, got)
		}
	}
	for name, got := range map[string]int{
		"incident feed": feed("/api/status/gate/feed.xml", "page-code", ip),
		"calendar":      feed("/api/status/gate/calendar.ics", "page-code", ip),
		"page":          verify("page-code", ip),
	} {
		if got != http.StatusTooManyRequests {
			t.Errorf("%s after the budget = %d, want 429", name, got)
		}
	}
	if got := feed("/api/status/gate/feed.xml", "page-code", otherIP); got != http.StatusOK {
		t.Errorf("another client = %d, want 200", got)
	}
	// Feed readers poll without an access code and are not counted.
	for range 10 {
		if got := feed("/api/status/gate/feed.xml?feed_token=feed-token", "", ip); got != http.StatusOK {
			t.Fatalf("feed token poll = %d, want 200", got)
		}
	}
}
