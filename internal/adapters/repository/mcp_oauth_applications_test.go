package repository_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func TestMCPOAuthApplicationsContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newTOTPReplayFixture(t, engine)
			for _, name := range []string{"OwnedPage", "RevokeSession", "StaleRegistration"} {
				t.Run(name, func(t *testing.T) { verifyOwnedApps(t, f, name) })
			}
		})
	}
}

func verifyOwnedApps(t *testing.T, f totpReplayFixture, scenario string) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const origin = "https://phoenix.example"
	const path = "/api/auth/connected-applications"
	policy, binding, exchange := oauthContractPolicy(t)
	issuer := repository.NewMCPOAuthStore(f.open(t))
	codes := services.NewMCPOAuthCodes(policy, issuer)
	reader := services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(f.open(t)))
	db := f.open(t)
	users := f.users(db)
	jwt := auth.NewJWTAuthenticator(rand.Text()+rand.Text(), 1, users)
	authSvc := services.NewAuthService(users, nil, jwt, nil)
	login := func(admin bool) (int64, string) {
		t.Helper()
		u := &domain.User{Username: rand.Text(), Active: true, Timezone: "UTC", IsAdmin: admin}
		must(users.Create(ctx, u))
		v, err := jwt.IssueSession(ctx, u.ID)
		must(err)
		return u.ID, v
	}
	uid, owner := login(false)
	adminID, admin := login(true)
	issue := func(user int64) (string, services.MCPOAuthTokens) {
		t.Helper()
		code, err := codes.IssueAfterConsent(ctx, user, binding)
		must(err)
		pair, err := codes.Exchange(ctx, code, exchange)
		must(err)
		p, _, err := reader.Authenticate(ctx, pair.Access)
		must(err)
		return strconv.FormatInt(p.GrantID, 10), pair
	}
	// Independent browser and resource-server pools. The production router
	// stays unchanged until the rest of the OAuth runtime is enabled.
	if scenario == "StaleRegistration" {
		var err error
		policy, err = services.NewMCPOAuthPolicy(origin, []services.MCPOAuthClient{{ID: binding.ClientID, Name: "Replacement", RedirectURI: binding.RedirectURI + "/other"}})
		must(err)
	}
	h := handlers.NewMCPOAuthApplicationHandlers(services.NewMCPOAuthAccess(policy, repository.NewMCPOAuthStore(db)), nil)
	e := echo.New()
	e.GET(path, h.List, middleware.AuthMiddleware(authSvc))
	e.DELETE(path+"/:id", h.Revoke, middleware.AuthMiddleware(authSvc))
	request := func(method, suffix, login, from string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, origin+path+suffix, nil)
		r.Header.Set(echo.HeaderAuthorization, "Bearer "+login)
		if from != "" {
			r.Header.Set("Origin", from)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		if w.Code != want || (want != 401 && w.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("%s status %d, want %d with protected response", method, w.Code, want)
		}
		return w.Body.String()
	}
	type page struct {
		Apps   []map[string]any `json:"applications"`
		Before string           `json:"next_before_id"`
	}
	list := func(login, suffix string) page {
		t.Helper()
		body := request(http.MethodGet, suffix, login, "", 200)
		var got page
		d := json.NewDecoder(strings.NewReader(body))
		d.DisallowUnknownFields()
		must(d.Decode(&got))
		if got.Apps == nil {
			t.Fatal("missing application list")
		}
		for _, item := range got.Apps {
			if len(item) != 7 || item["client_id"] != binding.ClientID {
				t.Fatal("unexpected grant projection")
			}
			for _, field := range []string{"grant_id", "client_name", "effective_scope", "issued_at", "expires_at", "last_used_at"} {
				if _, ok := item[field]; !ok {
					t.Fatalf("missing %s", field)
				}
			}
			for _, field := range []string{"issued_at", "expires_at", "last_used_at"} {
				if field == "last_used_at" && item[field] == nil {
					continue // Never used: null, not the epoch or the issue date.
				}
				raw, _ := item[field].(string)
				stamp, err := time.Parse(time.RFC3339, raw)
				if err != nil || stamp.Location() != time.UTC {
					t.Fatal("invalid UTC date")
				}
			}
		}
		return got
	}
	switch scenario {
	case "OwnedPage":
		_, err := codes.IssueAfterConsent(ctx, uid, binding)
		must(err)
		expired, _ := issue(uid)
		_, err = f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET expires_at=0 WHERE id=?", expired)
		must(err)
		if len(list(owner, "").Apps) != 0 {
			t.Fatal("pending or expired grants visible")
		}
		ids := make([]string, 51)
		for i := range ids {
			ids[i], _ = issue(uid)
		}
		_, err = f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET access_expires_at=0 WHERE id=?", ids[50])
		must(err)
		_, err = f.db.ExecContext(ctx, "UPDATE mcp_oauth_grants SET last_used_at=NULL WHERE id=?", ids[49])
		must(err)
		_, _ = issue(adminID)
		first := list(owner, "")
		if len(first.Apps) != 50 || first.Before != ids[1] {
			t.Fatal("page boundary or ownership mismatch")
		}
		if first.Apps[0]["last_used_at"] == nil || first.Apps[1]["last_used_at"] != nil {
			t.Fatal("last use missing after accepted access, or invented without one")
		}
		for i, item := range first.Apps {
			if item["grant_id"] != ids[50-i] || item["client_name"] != "Desktop" || item["effective_scope"] != "mcp:read" {
				t.Fatal("incorrect connection or order")
			}
		}
		_, _ = issue(uid)
		last := list(owner, "?before_id="+first.Before)
		if len(last.Apps) != 1 || last.Apps[0]["grant_id"] != ids[0] || last.Before != "" {
			t.Fatal("cursor did not survive concurrent insert")
		}
		for _, bad := range []string{"?user_id=1", "?before_id=0", "?before_id=01", "?before_id=1&before_id=2", "?before_id=1&bad=%zz"} {
			request(http.MethodGet, bad, owner, "", 400)
		}
	case "RevokeSession":
		id, pair := issue(uid)
		_, sibling := issue(uid)
		_, recheck, err := reader.Authenticate(ctx, pair.Access)
		must(err)
		if len(list(admin, "").Apps) != 0 {
			t.Fatal("admin listed foreign connections")
		}
		foreign := request(http.MethodDelete, "/"+id, admin, origin, 404)
		if request(http.MethodDelete, "/9223372036854775807", admin, origin, 404) != foreign {
			t.Fatal("foreign grant distinguishable")
		}
		pending, err := jwt.IssuePending2FATicket(ctx, uid)
		must(err)
		for _, invalid := range []string{pending, pair.Access, pair.Refresh} {
			request(http.MethodGet, "", invalid, "", 401)
		}
		request(http.MethodGet, "", owner, "https://other.example", 403)
		request(http.MethodDelete, "/"+id, owner, "", 403)
		request(http.MethodDelete, "/"+id, owner, "https://other.example", 403)
		request(http.MethodDelete, "/"+id+"?user_id=1", owner, origin, 400)
		request(http.MethodDelete, "/0"+id, owner, origin, 400)
		must(recheck(ctx))
		request(http.MethodDelete, "/"+id, owner, origin, 204)
		request(http.MethodDelete, "/"+id, owner, origin, 404)
		if !errors.Is(recheck(ctx), services.ErrMCPOAuthGrant) || len(list(owner, "").Apps) != 1 {
			t.Fatal("revocation did not invalidate only the selected grant")
		}
		if _, err := codes.Refresh(ctx, pair.Refresh, services.MCPOAuthRefreshRequest{ClientID: binding.ClientID, Resource: binding.Resource}); !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatal("revoked connection refreshed")
		}
		_, _, err = reader.Authenticate(ctx, sibling.Access)
		must(err)
	case "StaleRegistration":
		id, pair := issue(uid)
		got := list(owner, "")
		if len(got.Apps) != 1 || got.Apps[0]["grant_id"] != id || got.Apps[0]["client_name"] != nil || got.Apps[0]["effective_scope"] != nil {
			t.Fatal("stale grant inherited new client identity")
		}
		request(http.MethodDelete, "/"+id, owner, origin, 204)
		if _, _, err := reader.Authenticate(ctx, pair.Access); !errors.Is(err, services.ErrMCPOAuthGrant) {
			t.Fatal("stale grant survived revocation")
		}
	}
}
