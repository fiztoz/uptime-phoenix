package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type handlerCNAMERepo struct {
	cname *domain.StatusPageCNAME
}

func (r *handlerCNAMERepo) Create(_ context.Context, cname *domain.StatusPageCNAME) error {
	cp := *cname
	r.cname = &cp
	return nil
}

func (r *handlerCNAMERepo) Delete(_ context.Context, id int64) error {
	if r.cname != nil && r.cname.ID == id {
		r.cname = nil
	}
	return nil
}

func (r *handlerCNAMERepo) ListByStatusPage(_ context.Context, statusPageID int64) ([]*domain.StatusPageCNAME, error) {
	if r.cname == nil || r.cname.StatusPageID != statusPageID {
		return []*domain.StatusPageCNAME{}, nil
	}
	cp := *r.cname
	return []*domain.StatusPageCNAME{&cp}, nil
}

func (r *handlerCNAMERepo) GetByDomain(_ context.Context, domainName string) (*domain.StatusPageCNAME, error) {
	if r.cname == nil || r.cname.Domain != domainName {
		return nil, ports.ErrNotFound
	}
	cp := *r.cname
	return &cp, nil
}

func resolveDomainRequest(t *testing.T, sp *domain.StatusPage) *httptest.ResponseRecorder {
	t.Helper()

	pages := &handlerStatusPageRepo{page: sp}
	cnames := &handlerCNAMERepo{cname: &domain.StatusPageCNAME{
		ID:           1,
		StatusPageID: sp.ID,
		Domain:       "status.example.com",
	}}
	svc := services.NewStatusPageService(pages, nil, cnames, nil, nil, nil, nil)
	h := NewStatusPageHandlers(svc)
	req := httptest.NewRequest(http.MethodGet, "/api/status/resolve?domain=status.example.com", nil)
	rec := httptest.NewRecorder()

	if err := h.ResolveDomain(echo.New().NewContext(req, rec)); err != nil {
		t.Fatalf("resolve domain: %v", err)
	}
	return rec
}

func TestResolveDomain_UnpublishedPageReturnsNotFound(t *testing.T) {
	rec := resolveDomainRequest(t, &domain.StatusPage{
		ID:          42,
		Slug:        "draft",
		Title:       "Private operations",
		Description: "Unpublished metadata",
		Published:   false,
	})

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d; want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(body) != 1 || body["error"] != "not found" {
		t.Fatalf("unpublished page response = %#v; want only not-found error", body)
	}
}

func TestResolveDomain_PublishedProtectedPageReturnsSafeView(t *testing.T) {
	rec := resolveDomainRequest(t, &domain.StatusPage{
		ID:           42,
		Slug:         "public",
		Title:        "Public status",
		Published:    true,
		PasswordHash: "hashed:private-access-code",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if view["slug"] != "public" || view["has_access"] != true {
		t.Fatalf("published protected page view = %#v", view)
	}
	_, hasDomainHash := view["PasswordHash"]
	_, hasWireHash := view["password_hash"]
	if hasDomainHash || hasWireHash || strings.Contains(rec.Body.String(), "private-access-code") {
		t.Fatalf("password hash leaked in response: %s", rec.Body.String())
	}
}
