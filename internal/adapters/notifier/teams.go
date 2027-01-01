package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// TeamsSender implements NotificationSender for Microsoft Teams webhooks (MessageCard).
type TeamsSender struct{}

func init() { Register(TeamsSender{}) }

func (TeamsSender) Type() string { return "teams" }

func (TeamsSender) Validate(config map[string]any) error {
	if v, ok := config["webhook_url"].(string); !ok || v == "" {
		return fmt.Errorf("webhook_url is required")
	}
	return nil
}

func (TeamsSender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	webhookURL, _ := config["webhook_url"].(string)
	themeColor := "808080"
	var title, text string
	var facts []map[string]any
	targetLine := ""
	if alert.MonitorTarget != "" {
		targetLine = fmt.Sprintf("\nTarget: %s (%s)", alert.MonitorTarget, alert.MonitorType)
	}
	if isProbeConnection(alert) {
		themeColor = "FF0000"
		if alert.Status == domain.StatusUp {
			themeColor = "00FF00"
		}
		title, text = alertTitleWithPrefix("Phoenix Alert:", alert), alertBody(alert)
		facts = []map[string]any{{"name": "Probe", "value": probeAlertName(alert)}, {"name": "Location", "value": alert.ProbeLocation}, {"name": "Connection", "value": alert.Status.String()}}
	} else if isAuxiliaryAlert(alert) {
		themeColor = "FFA500"
		if isCapacityCondition(alert) {
			switch alert.ConditionState {
			case domain.ConditionStateOK:
				themeColor = "00FF00"
			case domain.ConditionStateError:
				themeColor = "FF0000"
			}
		}
		title = alertTitleWithPrefix("Phoenix Alert:", alert)
		text = alertBody(alert) + targetLine
		facts = []map[string]any{
			{"name": "Event", "value": alert.EventKind},
			{"name": "Monitor", "value": alert.MonitorName},
			{"name": "Time", "value": time.Now().Format(time.RFC3339)},
		}
		if isCertificateExpiry(alert) {
			facts = append(facts, map[string]any{"name": "Days remaining", "value": fmt.Sprintf("%d", alert.CertDaysRemaining)})
		} else {
			facts = append(facts,
				map[string]any{"name": "Condition", "value": alert.ConditionKind},
				map[string]any{"name": "State", "value": alert.ConditionState},
			)
		}
	} else {
		switch alert.Status {
		case domain.StatusUp:
			themeColor = "00FF00"
		case domain.StatusDown:
			themeColor = "FF0000"
		case domain.StatusPending:
			themeColor = "FFA500"
		case domain.StatusMaintenance:
			themeColor = "808080"
		}
		title = alertTitleWithPrefix("Phoenix Alert:", alert)
		text = alertBody(alert) + targetLine
		if alert.CheckOutput != "" {
			text += "\n" + disarmAggregatePrefix(alert, alert.CheckOutput)
		}
		facts = []map[string]any{
			{"name": "Status", "value": alert.Status.String()},
			{"name": "Monitor", "value": alert.MonitorName},
			{"name": "Time", "value": time.Now().Format(time.RFC3339)},
		}
	}

	sections := []map[string]any{
		{
			"activityTitle": title,
			"facts":         facts,
		},
	}

	body := map[string]any{
		"@type":      "MessageCard",
		"@context":   "http://schema.org/extensions",
		"themeColor": themeColor,
		"summary":    title,
		"title":      title,
		"text":       text,
		"sections":   sections,
	}
	payload, _ := json.Marshal(body)

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	doReq := func(c context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(c, http.MethodPost, webhookURL, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return notifierHTTPClient(req.Context()).Do(req)
	}

	resp, err := retryWithBackoff(ctx, doReq)
	if err != nil {
		return fmt.Errorf("teams: sending message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// A Workflows webhook accepts a message with 202.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return providerStatusError("teams: webhook error", resp)
	}
	return nil
}
