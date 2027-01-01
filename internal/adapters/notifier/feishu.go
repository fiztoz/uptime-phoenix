package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// FeishuSender implements NotificationSender for Feishu/Lark webhook bot.
type FeishuSender struct{}

func init() { Register(FeishuSender{}) }

func (FeishuSender) Type() string { return "feishu" }

func (FeishuSender) Validate(config map[string]any) error {
	if v, ok := config["webhook_url"].(string); !ok || v == "" {
		return fmt.Errorf("feishu: webhook_url is required (Feishu bot webhook URL)")
	}
	return nil
}

func (FeishuSender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	webhookURL, _ := config["webhook_url"].(string)

	emoji := "✅"
	color := "green"
	var headerContent string
	targetLine := ""
	if alert.MonitorTarget != "" {
		targetLine = fmt.Sprintf("**Target:** %s\n", alert.MonitorTarget)
	}
	bodyContent := fmt.Sprintf("**Monitor:** %s\n**Type:** %s\n%s**Message:** %s", alert.MonitorName, alert.MonitorType, targetLine, alertBody(alert))
	if isProbeConnection(alert) {
		color = "red"
		if alert.Status == domain.StatusUp {
			color = "green"
		}
		headerContent = fmt.Sprintf("%s %s", alertEmoji(alert), alertTitle(alert))
		bodyContent = alertBody(alert)
	} else if isAuxiliaryAlert(alert) {
		emoji = alertEmoji(alert)
		color = "orange"
		if isCapacityCondition(alert) {
			switch alert.ConditionState {
			case domain.ConditionStateOK:
				color = "green"
			case domain.ConditionStateError:
				color = "red"
			}
		}
		headerContent = fmt.Sprintf("%s %s", emoji, alertTitle(alert))
		bodyContent = fmt.Sprintf("**Monitor:** %s\n**Type:** %s\n%s**Event:** %s\n**Message:** %s",
			alert.MonitorName, alert.MonitorType, targetLine, alert.EventKind, alertBody(alert))
	} else {
		switch alert.Status {
		case domain.StatusDown:
			emoji = "🔴"
			color = "red"
		case domain.StatusMaintenance:
			emoji = "🔧"
			color = "grey"
		case domain.StatusPending:
			emoji = "⏳"
			color = "orange"
		}
		headerContent = fmt.Sprintf("%s %s — %s%s", emoji, alert.MonitorName, alert.Status, aggregateTitleSuffix(alert))
	}

	// Feishu interactive card message.
	card := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"header": map[string]any{
				"title": map[string]any{
					"tag":     "plain_text",
					"content": headerContent,
				},
				"template": color,
			},
			"elements": []any{
				map[string]any{
					"tag": "div",
					"text": map[string]any{
						"tag":     "lark_md",
						"content": bodyContent,
					},
				},
			},
		},
	}
	payload, _ := json.Marshal(card)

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
		return fmt.Errorf("feishu: sending message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return providerStatusError("feishu: api error", resp)
	}
	return feishuAnswer(resp.Body)
}

// feishuAnswer reads the result from the body: Feishu answers 200 also when it
// refuses a message.
func feishuAnswer(body io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxProviderAnswer))
	if err != nil {
		return fmt.Errorf("feishu: reading answer: %w", err)
	}
	var answer struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	// An answer in another form leaves the code at 0 and says nothing about a refusal.
	_ = json.Unmarshal(raw, &answer)
	if answer.Code == 0 || answer.Code == http.StatusOK {
		return nil
	}
	refusal := fmt.Errorf("feishu: api error code %d: %s", answer.Code, answer.Msg)
	switch {
	case answer.Code == 11232: // too many messages
		return refusedWithStatus(http.StatusTooManyRequests, refusal)
	case answer.Code == 9499, answer.Code >= 19000 && answer.Code < 20000: // content, address, keyword or signature
		return refusedWithStatus(http.StatusBadRequest, refusal)
	default:
		return refusal
	}
}
