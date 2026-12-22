package checker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/netguard"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestClassifyFailure(t *testing.T) {
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	for _, tc := range []struct {
		name string
		err  error
		want domain.FailureClass
	}{
		{"none", nil, ""},
		{"unrecognized", errors.New("token=secret"), ""},
		{"deadline", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), domain.FailureTimeout},
		{"lookup", dial(&net.DNSError{Err: "no such host", Name: "x.invalid"}), domain.FailureDNS},
		{"lookup timeout", dial(&net.DNSError{Err: "timeout", IsTimeout: true}), domain.FailureTimeout},
		{"refused", dial(errors.New("connection refused")), domain.FailureConnect},
		{"closed early", fmt.Errorf("read: %w", io.EOF), domain.FailureConnect},
		{"blocked before dialing", dial(fmt.Errorf("%w: 10.0.0.1", netguard.ErrBlocked)), domain.FailureBlocked},
		{"certificate", &tls.CertificateVerificationError{Err: errors.New("expired")}, domain.FailureTLS},
		{"TLS alert", &net.OpError{Op: "remote error", Err: errors.New("tls: handshake failure")}, domain.FailureTLS},
		{"proxy", &net.OpError{Op: "proxyconnect", Err: dial(errors.New("connection refused"))}, domain.FailureProxy},
	} {
		if got := classifyFailure(tc.err); got != (domain.CheckFailure{Class: tc.want}) {
			t.Errorf("%s: %+v, want class %q", tc.name, got, tc.want)
		}
	}
}

func TestHTTPChecker_Check_FailureClass(t *testing.T) {
	respond := func(code int, body string) func(*testing.T) string {
		return func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		}
	}
	for _, tc := range []struct {
		name   string
		target func(*testing.T) string
		config map[string]any
		want   domain.CheckFailure
	}{
		{"up", respond(200, "ok"), nil, domain.CheckFailure{}},
		{"status", respond(500, ""), nil, domain.CheckFailure{Class: domain.FailureHTTPStatus, HTTPStatus: 500}},
		{"keyword", respond(200, "ok"), map[string]any{"keyword": "Welcome"}, domain.CheckFailure{Class: domain.FailureKeyword}},
		{"keyword regex", respond(200, "ok"), map[string]any{"keyword_regex": "^Welcome"}, domain.CheckFailure{Class: domain.FailureKeyword}},
		{"JSON", respond(200, "{}"), map[string]any{"json_query": "status"}, domain.CheckFailure{Class: domain.FailureJSONAssertion}},
		{"auth", respond(200, "ok"), map[string]any{"auth_method": "bearer"}, domain.CheckFailure{Class: domain.FailureAuth}},
		{"unfollowed redirect", func(t *testing.T) string { return redirectFixture(t, 303) }, map[string]any{"follow_redirects": false}, domain.CheckFailure{Class: domain.FailureHTTPStatus, HTTPStatus: 303, CrossHost: true}},
		{"keyword on a block page", func(t *testing.T) string { return redirectFixture(t, 303) }, map[string]any{"keyword": "Welcome"}, domain.CheckFailure{Class: domain.FailureKeyword, CrossHost: true}},
		{"cross-host assertion", func(t *testing.T) string { return redirectFixture(t, 303) }, map[string]any{"treat_cross_host_redirect_as_down": true}, domain.CheckFailure{Class: domain.FailureRedirect, CrossHost: true}},
		{"redirect loop", func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusFound) }))
			t.Cleanup(srv.Close)
			return srv.URL
		}, nil, domain.CheckFailure{Class: domain.FailureRedirect}},
		{"refused", func(t *testing.T) string {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			return srv.URL
		}, nil, domain.CheckFailure{Class: domain.FailureConnect}},
		{"untrusted certificate", func(t *testing.T) string {
			srv := httptest.NewTLSServer(http.NotFoundHandler())
			t.Cleanup(srv.Close)
			return srv.URL
		}, nil, domain.CheckFailure{Class: domain.FailureTLS}},
		{"timeout", func(t *testing.T) string {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(release) })
			return srv.URL
		}, map[string]any{"timeout": 1.0}, domain.CheckFailure{Class: domain.FailureTimeout}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"url": tc.target(t)}
			for k, v := range tc.config {
				config[k] = v
			}
			ctx, cancel := context.WithTimeout(adminCtx(), 10*time.Second)
			defer cancel()
			result, err := HTTPChecker{}.Check(ctx, config)
			if err != nil || result.Failure != tc.want {
				t.Fatalf("got %+v (%q, %v), want %+v", result.Failure, result.Message, err, tc.want)
			}
		})
	}
}
