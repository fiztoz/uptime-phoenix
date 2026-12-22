package checker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// redirectFixture serves a page on 127.0.0.1 and a site on localhost that
// redirects to it, so the two have different host names. The Location carries
// everything that must never reach a message.
func redirectFixture(t *testing.T, code int) (site string) {
	t.Helper()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("Access denied"))
	}))
	t.Cleanup(page.Close)
	location := strings.Replace(page.URL, "http://", "http://loc-user:loc-pass@", 1) + "/loc-path?token=loc-secret#loc-fragment"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(code)
	}))
	t.Cleanup(origin.Close)
	return strings.Replace(origin.URL, "127.0.0.1", "localhost", 1)
}

func TestHTTPChecker_Check_CrossHostRedirect(t *testing.T) {
	probeCtx := domain.WithOutboundTrust(context.Background(), domain.OutboundTrustProbe)
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		config map[string]any
		status domain.Status
		want   string
	}{
		{"up names the host", adminCtx(), nil, domain.StatusUp, "200 - OK (redirected to different host 127.0.0.1 after 1 hop)"},
		{"keyword miss explains the block page", adminCtx(), map[string]any{"keyword": "Welcome"}, domain.StatusDown, `keyword "Welcome" not found in response body (redirected to different host 127.0.0.1 after 1 hop)`},
		{"not followed names the target", adminCtx(), map[string]any{"follow_redirects": false}, domain.StatusDown, "unexpected status code: 303 (redirects to host 127.0.0.1)"},
		{"assertion", adminCtx(), map[string]any{"treat_cross_host_redirect_as_down": true}, domain.StatusDown, "cross-host redirect not allowed (redirected to different host 127.0.0.1 after 1 hop)"},
		{"assertion on an accepted 3xx", adminCtx(), map[string]any{"treat_cross_host_redirect_as_down": true, "follow_redirects": false, "accepted_statuscodes": []any{"303"}}, domain.StatusDown, "cross-host redirect not allowed (redirects to host 127.0.0.1)"},
		{"assertion switched off", adminCtx(), map[string]any{"treat_cross_host_redirect_as_down": false}, domain.StatusUp, "200 - OK (redirected to different host 127.0.0.1 after 1 hop)"},
		{"probe does not name the host", probeCtx, nil, domain.StatusUp, "200 - OK (redirected to a different host after 1 hop)"},
		{"probe does not name an unfollowed host", probeCtx, map[string]any{"follow_redirects": false}, domain.StatusDown, "unexpected status code: 303 (redirects to a different host)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"url": redirectFixture(t, http.StatusSeeOther)}
			for k, v := range tc.config {
				config[k] = v
			}
			result, err := HTTPChecker{}.Check(tc.ctx, config)
			if err != nil || result.Status != tc.status || result.Message != tc.want {
				t.Fatalf("got %s %q (%v), want %s %q", result.Status, result.Message, err, tc.status, tc.want)
			}
		})
	}
}

func TestHTTPChecker_Check_SameHostRedirectKeepsMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/home" {
			http.Redirect(w, r, "/home?token=loc-secret", http.StatusFound)
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		follow bool
		status domain.Status
		want   string
	}{
		{true, domain.StatusUp, "200 - OK"},
		{false, domain.StatusDown, "unexpected status code: 302 (redirects to host 127.0.0.1)"},
	} {
		result, err := HTTPChecker{}.Check(adminCtx(), map[string]any{
			"url": srv.URL, "follow_redirects": tc.follow, "treat_cross_host_redirect_as_down": true,
		})
		if err != nil || result.Status != tc.status || result.Message != tc.want {
			t.Fatalf("follow=%v: got %s %q (%v)", tc.follow, result.Status, result.Message, err)
		}
	}
}

// Every way a request can fail after a redirect keeps the Location's path,
// query, fragment and userinfo out of the message.
func TestHTTPChecker_Check_RedirectErrorsHideLocation(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	const secret = "/loc-path?token=loc-secret#loc-fragment"
	for name, location := range map[string]string{
		"target refuses the connection": strings.Replace(gone.URL, "http://", "http://loc-user:loc-pass@", 1) + secret,
		"unsupported scheme":            "ftp://loc-user:loc-pass@files.example" + secret,
		"unreadable location":           "http://loc-user:loc-pass@bad host" + secret,
		"loop":                          secret,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
			}))
			defer srv.Close()
			result, err := HTTPChecker{}.Check(adminCtx(), map[string]any{"url": srv.URL})
			if err != nil || result.Status != domain.StatusDown || !strings.HasPrefix(result.Message, "request failed: ") {
				t.Fatalf("got %s %q (%v)", result.Status, result.Message, err)
			}
			if strings.Contains(result.Message, "loc-") {
				t.Fatalf("Location leaked into the message: %q", result.Message)
			}
		})
	}
}

func TestRedirectTrace(t *testing.T) {
	for _, tc := range []struct {
		origin, target string
		cross          bool
		want           string
	}{
		{"https://example.com", "https://www.example.com/", false, "redirects to host www.example.com"},
		{"https://www.example.com", "https://EXAMPLE.com.:8443/", false, "redirects to host example.com"},
		{"https://example.com", "https://login.example.com/", true, "redirects to host login.example.com"},
		{"https://example.com", "https://täst.example/", true, "redirects to a different host"},
		{"https://example.com", "https://[2001:db8::1]/", true, "redirects to host 2001:db8::1"},
	} {
		origin, err := url.Parse(tc.origin)
		if err != nil {
			t.Fatal(err)
		}
		target, err := url.Parse(tc.target)
		if err != nil {
			t.Fatal(err)
		}
		trace := redirectTrace{origin: redirectHost(origin), target: redirectHost(target)}
		if trace.crossHost() != tc.cross || trace.describe(true) != tc.want {
			t.Errorf("%s to %s: cross=%v %q", tc.origin, tc.target, trace.crossHost(), trace.describe(true))
		}
	}
}

func TestHTTPChecker_Validate_CrossHostRedirectOption(t *testing.T) {
	config := map[string]any{"url": "https://example.com", "treat_cross_host_redirect_as_down": "yes"}
	if err := (HTTPChecker{}).Validate(config); err == nil {
		t.Fatal("a text value would silently leave the assertion off")
	}
	config["treat_cross_host_redirect_as_down"] = true
	if err := (HTTPChecker{}).Validate(config); err != nil {
		t.Fatal(err)
	}
}
