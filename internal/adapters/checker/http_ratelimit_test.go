package checker

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestHTTPChecker_Check_RateLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       int
		retryAfter string
		accepted   []any
		status     domain.Status
		limited    bool
		after      time.Duration
	}{
		{"429 with seconds", 429, "120", nil, domain.StatusDown, true, 2 * time.Minute},
		{"429 without a header", 429, "", nil, domain.StatusDown, true, 0},
		{"429 with an unreadable header", 429, "soon", nil, domain.StatusDown, true, 0},
		{"503 with seconds", 503, "30", nil, domain.StatusDown, true, 30 * time.Second},
		{"503 without a header", 503, "", nil, domain.StatusDown, false, 0},
		{"500 with a header", 500, "30", nil, domain.StatusDown, false, 0},
		{"accepted 429 keeps its pace", 429, "120", []any{"429"}, domain.StatusUp, false, 0},
		{"200", 200, "120", nil, domain.StatusUp, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.code)
			}))
			defer srv.Close()
			config := map[string]any{"url": srv.URL}
			if tc.accepted != nil {
				config["accepted_statuscodes"] = tc.accepted
			}
			result, err := HTTPChecker{}.Check(t.Context(), config)
			if err != nil || result.Status != tc.status {
				t.Fatalf("status %s, error %v, message %q", result.Status, err, result.Message)
			}
			if (result.RateLimit != nil) != tc.limited {
				t.Fatalf("rate limit = %+v, want limited=%v", result.RateLimit, tc.limited)
			}
			if tc.limited && result.RateLimit.RetryAfter != tc.after {
				t.Fatalf("retry after %s, want %s", result.RateLimit.RetryAfter, tc.after)
			}
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"", 0, false},
		{"-5", 0, false},
		{"0", 0, true},
		{" 7 ", 7 * time.Second, true},
		{"9223372036854775807", (1<<31 - 1) * time.Second, true},
		{"Tue, 22 Dec 2026 10:01:30 GMT", 90 * time.Second, true},
		{"Tue, 22 Dec 2026 09:00:00 GMT", 0, true},
		{"tomorrow", 0, false},
	} {
		if got, ok := parseRetryAfter(tc.value, now); got != tc.want || ok != tc.ok {
			t.Errorf("parseRetryAfter(%q) = %s, %v; want %s, %v", tc.value, got, ok, tc.want, tc.ok)
		}
	}
}
