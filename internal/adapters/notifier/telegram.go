package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// TelegramSender implements NotificationSender for Telegram Bot API.
type TelegramSender struct{}

func init() { Register(TelegramSender{}) }

func (TelegramSender) Type() string { return "telegram" }

func (TelegramSender) Validate(config map[string]any) error {
	if v, ok := config["bot_token"].(string); !ok || v == "" {
		return fmt.Errorf("bot_token is required")
	}
	if v, ok := config["chat_id"].(string); !ok || v == "" {
		// chat_id can be numeric string or int in JSONB
		if _, ok2 := config["chat_id"].(float64); !ok2 {
			if _, ok3 := config["chat_id"].(int); !ok3 {
				return fmt.Errorf("chat_id is required")
			}
		}
	}
	return nil
}

func (TelegramSender) Send(ctx context.Context, config map[string]any, alert domain.AlertContext) error {
	botToken, _ := config["bot_token"].(string)
	chatID := fmt.Sprintf("%v", config["chat_id"]) // support string or number

	// The bold parts are sent as positions. A parse mode would make Telegram
	// refuse every alert with a single _, * or ` in a name or a message.
	alert = shortenAlert(alert, 3000)
	var text telegramText
	if isAuxiliaryAlert(alert) {
		text.plain(alertEmoji(alert) + " ")
		text.bold(alertTitle(alert))
		text.plain("\n" + alertBody(alert))
	} else {
		text.plain(alertEmoji(alert) + " ")
		text.bold(alert.MonitorName)
		text.plain(" is ")
		text.bold(alert.Status.String())
		text.plain(aggregateTitleSuffix(alert) + "\n" + alertBody(alert))
		if alert.CheckOutput != "" {
			text.plain("\n" + disarmAggregatePrefix(alert, alert.CheckOutput))
		}
	}
	payload, _ := json.Marshal(map[string]any{
		"chat_id":  chatID,
		"text":     shortenText(text.String(), 4096),
		"entities": text.entities,
	})

	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", botToken)

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	doReq := func(c context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(c, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return notifierHTTPClient(req.Context()).Do(req)
	}

	resp, err := retryWithBackoff(ctx, doReq)
	if err != nil {
		return fmt.Errorf("telegram: sending message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return providerStatusError("telegram: api error", resp)
	}
	return nil
}

// telegramText is a message with the positions of its bold parts, in UTF-16
// code units as Telegram counts them.
type telegramText struct {
	strings.Builder
	length   int
	entities []telegramEntity
}

type telegramEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

func (t *telegramText) plain(s string) {
	t.WriteString(s)
	t.length += textLength(s)
}

func (t *telegramText) bold(s string) {
	if length := textLength(s); length > 0 {
		t.entities = append(t.entities, telegramEntity{Type: "bold", Offset: t.length, Length: length})
	}
	t.plain(s)
}
