package notifier

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// A channel's address often is its credential, and failed sends are logged.
func TestRequestErrorsLeaveOutTheAddress(t *testing.T) {
	const fixture = "fixture-channel-address"
	cause := errors.New("connection refused by test")
	original := notifierHTTPClient
	t.Cleanup(func() { notifierHTTPClient = original })
	notifierHTTPClient = func(context.Context) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, cause })}
	}

	for _, tc := range []struct {
		sender interface {
			Send(context.Context, map[string]any, domain.AlertContext) error
		}
		config map[string]any
	}{
		{&TelegramSender{}, map[string]any{"bot_token": fixture, "chat_id": "1"}},
		{&WebhookSender{}, map[string]any{"url": "https://example.test/" + fixture}},
		{&SlackSender{}, map[string]any{"webhook_url": "https://example.test/" + fixture}},
	} {
		err := tc.sender.Send(t.Context(), tc.config, domain.AlertContext{MonitorName: "api", Status: domain.StatusDown})
		if !errors.Is(err, cause) {
			t.Fatalf("%T: error = %v, want the cause kept", tc.sender, err)
		}
		if strings.Contains(err.Error(), fixture) {
			t.Errorf("%T: error carries the channel address", tc.sender)
		}
	}
}

func TestRequestErrorsLeaveOutTheAddressAfterRetry(t *testing.T) {
	const fixture = "fixture-channel-address"
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	calls := 0
	_, err := retryWithBackoff(t.Context(), func(ctx context.Context) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody}, nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/"+fixture, http.NoBody)
		if err != nil {
			return nil, err
		}
		return http.DefaultClient.Do(req)
	})
	if err == nil || calls != 2 {
		t.Fatalf("error = %v after %d calls, want a failed retry", err, calls)
	}
	if strings.Contains(err.Error(), fixture) {
		t.Error("error carries the channel address")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
