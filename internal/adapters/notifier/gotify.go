package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// GotifySender implements NotificationSender for Gotify.
type GotifySender struct{}

func init() { Register(GotifySender{}) }

func (GotifySender) Type() string { return "gotify" }

func (GotifySender) Validate(config map[string]any) error {
	if v, ok := config["server_url"].(string); !ok || v == "" {
		return fmt.Errorf("server_url is required")
	}
	if v, ok := config["app_token"].(string); !ok || v == "" {
		return fmt.Errorf("app_token is required")
	}
	return nil
}

// gotifyProblemPriority is the channel's own priority for alerts about a
// problem, or fallback when it has none that Gotify's 0-10 scale allows.
func gotifyProblemPriority(config map[string]any, fallback int) int {
	var value float64
	switch p := config["priority"].(type) {
	case float64:
		value = p
	case int:
		value = float64(p)
	default:
		return fallback
	}
	if value < 0 || value > 10 || value != math.Trunc(value) {
		return fallback
	}
	return int(value)
}

func (GotifySender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	server, _ := config["server_url"].(string)
	token, _ := config["app_token"].(string)
	priority := 5
	var title, message string
	if isAuxiliaryAlert(alert) {
		priority = gotifyProblemPriority(config, 8)
		if isCapacityCondition(alert) && alert.ConditionState == domain.ConditionStateOK || isProbeConnection(alert) && alert.Status == domain.StatusUp {
			priority = 0
		}
		title = alertTitleWithPrefix("Phoenix:", alert)
		message = alertBody(alert)
	} else {
		switch alert.Status {
		case domain.StatusUp:
			priority = 0
		case domain.StatusDown:
			priority = gotifyProblemPriority(config, 10)
		case domain.StatusPending:
			priority = 5
		case domain.StatusMaintenance:
			priority = 2
		}
		title = alertTitleWithPrefix("Phoenix:", alert)
		message = alertBody(alert)
		if alert.CheckOutput != "" {
			message += "\n" + disarmAggregatePrefix(alert, alert.CheckOutput)
		}
	}

	body := map[string]any{
		"title":    title,
		"message":  message,
		"priority": priority,
	}
	payload, _ := json.Marshal(body)

	// token in query param
	fullURL := fmt.Sprintf("%s/message?token=%s", server, url.QueryEscape(token))

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	doReq := func(c context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(c, http.MethodPost, fullURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return notifierHTTPClient(req.Context()).Do(req)
	}

	resp, err := retryWithBackoff(ctx, doReq)
	if err != nil {
		return fmt.Errorf("gotify: sending message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("gotify: api error status %d: %s", resp.StatusCode, string(b))
	}
	return nil
}
