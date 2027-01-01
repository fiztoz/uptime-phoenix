package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// BarkSender implements NotificationSender for Bark (iOS push notification app).
type BarkSender struct{}

func init() { Register(BarkSender{}) }

func (BarkSender) Type() string { return "bark" }

func (BarkSender) Validate(config map[string]any) error {
	if v, ok := config["server_url"].(string); !ok || v == "" {
		return fmt.Errorf("bark: server_url is required (e.g. https://api.day.app)")
	}
	if v, ok := config["device_key"].(string); !ok || v == "" {
		return fmt.Errorf("bark: device_key is required")
	}
	return nil
}

func (BarkSender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	serverURL, _ := config["server_url"].(string)
	deviceKey, _ := config["device_key"].(string)

	// A push message holds 4 KB in all, and one character takes up to three bytes.
	alert = shortenAlert(alert, 900)
	var title, body string
	if isAuxiliaryAlert(alert) {
		title = fmt.Sprintf("%s %s", alertEmoji(alert), alertTitle(alert))
		body = alertBody(alert)
	} else {
		emoji := "✅"
		switch alert.Status {
		case domain.StatusDown:
			emoji = "🔴"
		case domain.StatusMaintenance:
			emoji = "🔧"
		case domain.StatusPending:
			emoji = "⏳"
		}
		title = fmt.Sprintf("%s %s%s", emoji, alert.MonitorName, aggregateTitleSuffix(alert))
		body = fmt.Sprintf("Status: %s\n%s", alert.Status, alertBody(alert))
	}

	// Bark supports both GET and POST. Use POST for reliability.
	payload, _ := json.Marshal(map[string]any{
		"title": title,
		"body":  domain.StorableText(body, 3000),
		"group": "Phoenix",
		"icon":  "",
		"sound": "",
		"url":   "",
	})

	apiURL := fmt.Sprintf("%s/%s", serverURL, url.PathEscape(deviceKey))

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	doReq := func(c context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(c, http.MethodPost, apiURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return notifierHTTPClient(req.Context()).Do(req)
	}

	resp, err := retryWithBackoff(ctx, doReq)
	if err != nil {
		return fmt.Errorf("bark: sending message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return providerStatusError("bark: api error", resp)
	}
	return nil
}
