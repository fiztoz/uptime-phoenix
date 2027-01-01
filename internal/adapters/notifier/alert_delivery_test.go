package notifier

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const testAckURL = "https://status.example.test/ack/fixture"

// sendThroughServer sends alert through a provider that answers status and body,
// and returns what the provider received.
func sendThroughServer(t *testing.T, name string, alert domain.AlertContext, status int, answer string) (string, error) {
	t.Helper()
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received <- string(body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	target, err := http.NewRequest(http.MethodPost, server.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	installLineTransport(t, &lineTestTransport{target: target.URL})
	sender, ok := Get(name)
	if !ok {
		t.Fatalf("no sender %q", name)
	}
	config := map[string]any{
		"webhook_url": server.URL, "url": server.URL, "server_url": server.URL, "device_key": "test", "app_token": "test",
		"bot_token": "test", "chat_id": "test", "channel_access_token": "test", "user_id": "test",
	}
	err = sender.Send(t.Context(), config, alert)
	select {
	case body := <-received:
		return body, err
	default: // refused before it was sent
		return "", err
	}
}

func units(s string) int { return len(utf16.Encode([]rune(s))) }

// A provider refuses a text over its limit, and the alert is lost with it.
func TestLongAlertsFitTheProvider(t *testing.T) {
	for name, output := range map[string]string{
		"ascii": strings.Repeat("line of an error page\n", 200),
		"thai":  strings.Repeat("ข้อผิดพลาด ", 200),
		"emoji": strings.Repeat("🔥", 1000),
	} {
		alert := domain.AlertContext{
			MonitorName: strings.Repeat("ช", 255), MonitorType: "http", MonitorTarget: "https://example.test", Status: domain.StatusDown,
			Message: output + "\nAcknowledge: " + testAckURL, CheckOutput: output, AckURL: testAckURL,
		}
		t.Run(name+"/discord", func(t *testing.T) {
			body, err := sendThroughServer(t, "discord", alert, http.StatusNoContent, "")
			if err != nil {
				t.Fatal(err)
			}
			var sent struct {
				Embeds []struct{ Title, Description string }
			}
			if err := json.Unmarshal([]byte(body), &sent); err != nil || len(sent.Embeds) != 1 {
				t.Fatalf("payload %q: %v", body, err)
			}
			embed := sent.Embeds[0]
			if units(embed.Title) > 256 || units(embed.Description) > 4096 || units(embed.Description) < 500 {
				t.Errorf("title %d, description %d units", units(embed.Title), units(embed.Description))
			}
			if !strings.Contains(body, testAckURL) {
				t.Error("no link to acknowledge")
			}
		})
		t.Run(name+"/telegram", func(t *testing.T) {
			body, err := sendThroughServer(t, "telegram", alert, http.StatusOK, `{"ok":true}`)
			if err != nil {
				t.Fatal(err)
			}
			var sent struct{ Text string }
			if err := json.Unmarshal([]byte(body), &sent); err != nil {
				t.Fatal(err)
			}
			if n := units(sent.Text); n > 4096 || n < 500 || !strings.Contains(sent.Text, testAckURL) {
				t.Errorf("text has %d units, link kept: %t", n, strings.Contains(sent.Text, testAckURL))
			}
		})
		t.Run(name+"/slack", func(t *testing.T) {
			body, err := sendThroughServer(t, "slack", alert, http.StatusOK, "ok")
			if err != nil {
				t.Fatal(err)
			}
			var sent struct {
				Blocks []struct {
					Type string
					Text struct{ Text string }
				}
			}
			if err := json.Unmarshal([]byte(body), &sent); err != nil {
				t.Fatal(err)
			}
			for _, block := range sent.Blocks {
				limit := map[string]int{"header": 150, "section": 3000, "context": 0}[block.Type]
				if units(block.Text.Text) > limit {
					t.Errorf("%s has %d units, want at most %d", block.Type, units(block.Text.Text), limit)
				}
			}
			if !strings.Contains(body, testAckURL) {
				t.Error("no link to acknowledge")
			}
		})
		t.Run(name+"/line", func(t *testing.T) {
			body, err := sendThroughServer(t, "line", alert, http.StatusOK, "{}")
			if err != nil || !strings.Contains(body, testAckURL) {
				t.Errorf("error %v, link kept: %t", err, strings.Contains(body, testAckURL))
			}
		})
		t.Run(name+"/bark", func(t *testing.T) {
			body, err := sendThroughServer(t, "bark", alert, http.StatusOK, `{"code":200}`)
			if err != nil || len(body) > 4096 || !strings.Contains(body, testAckURL) {
				t.Errorf("error %v, %d bytes, link kept: %t", err, len(body), strings.Contains(body, testAckURL))
			}
		})
	}
}

// Rendered layouts are shortened as well: the provider would refuse them.
func TestLongDiscordLayoutIsShortened(t *testing.T) {
	alert := domain.AlertContext{
		MonitorName: "api", Status: domain.StatusDown, Message: strings.Repeat("x", 4000),
		TemplateTitle: "{{ monitor.name }} " + strings.Repeat("t", 300), TemplateBody: "{{ message }}{{ message }}",
	}
	body, err := sendThroughServer(t, "discord", alert, http.StatusNoContent, "")
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Embeds []struct{ Title, Description string }
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil || len(sent.Embeds) != 1 {
		t.Fatalf("payload: %v", err)
	}
	if units(sent.Embeds[0].Title) > 256 || units(sent.Embeds[0].Description) > 4096 {
		t.Errorf("title %d, description %d units", units(sent.Embeds[0].Title), units(sent.Embeds[0].Description))
	}
}

// With a parse mode, Telegram refuses a message that has a single formatting
// character in it.
func TestTelegramTextNeedsNoEscaping(t *testing.T) {
	alert := domain.AlertContext{MonitorName: "🔥 pay_api", Status: domain.StatusDown, Message: "GET /a_b*c`d [x failed"}
	body, err := sendThroughServer(t, "telegram", alert, http.StatusOK, `{"ok":true}`)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Text      string
		ParseMode string `json:"parse_mode"`
		Entities  []struct {
			Type           string
			Offset, Length int
		}
	}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.ParseMode != "" {
		t.Errorf("parse mode %q would read the names as formatting", sent.ParseMode)
	}
	if want := "🔴 🔥 pay_api is DOWN\nGET /a_b*c`d [x failed"; sent.Text != want {
		t.Errorf("text = %q, want %q", sent.Text, want)
	}
	var bold []string
	text := utf16.Encode([]rune(sent.Text))
	for _, entity := range sent.Entities {
		if entity.Type == "bold" && entity.Offset+entity.Length <= len(text) {
			bold = append(bold, string(utf16.Decode(text[entity.Offset:entity.Offset+entity.Length])))
		}
	}
	if strings.Join(bold, "|") != "🔥 pay_api|DOWN" {
		t.Errorf("bold parts = %q", bold)
	}
}

func TestProviderAnswers(t *testing.T) {
	alert := domain.AlertContext{MonitorName: "api", Status: domain.StatusDown, Message: "failed"}
	for _, tc := range []struct {
		name, sender string
		status       int
		answer       string
		sent, retry  bool
	}{
		{"Teams workflow accepts", "teams", http.StatusAccepted, "", true, false},
		{"Feishu accepts", "feishu", http.StatusOK, `{"code":0,"msg":"success"}`, true, false},
		{"Feishu refuses the signature", "feishu", http.StatusOK, `{"code":19021,"msg":"sign match fail"}`, false, false},
		{"Feishu is busy", "feishu", http.StatusOK, `{"code":11232,"msg":"frequency limited"}`, false, true},
		{"server error that names authentication", "webhook", http.StatusServiceUnavailable, "authentication backend is down", false, true},
		{"server error that names a 401", "webhook", http.StatusBadGateway, "upstream said 401 unauthorized", false, true},
		{"server error that calls something invalid", "slack", http.StatusInternalServerError, "invalid state", false, true},
		{"refused credentials", "webhook", http.StatusUnauthorized, "no", false, false},
		{"refused message", "slack", http.StatusBadRequest, "no", false, false},
		{"missing route", "webhook", http.StatusNotFound, "default backend", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sendThroughServer(t, tc.sender, alert, tc.status, tc.answer)
			if (err == nil) != tc.sent {
				t.Fatalf("error = %v, want sent %t", err, tc.sent)
			}
			if code, retry := services.ClassifyDeliveryError(err); retry != tc.retry {
				t.Errorf("%s: retry = %t, want %t (%v)", code, retry, tc.retry, err)
			}
		})
	}
}

// The name of a host says nothing about why a connection to it failed.
func TestFailedConnectionIsRetried(t *testing.T) {
	config := map[string]any{"url": "https://auth-unauthorized.invalid/hook"}
	err := (WebhookSender{}).Send(t.Context(), config, domain.AlertContext{MonitorName: "api", Status: domain.StatusDown})
	if err == nil {
		t.Skip("the test host answers here")
	}
	if code, retry := services.ClassifyDeliveryError(err); !retry {
		t.Errorf("%s: a failed connection is final: %v", code, err)
	}
}

// The form stores the addresses as one text and "Use TLS" as a word.
func TestSMTPReadsWhatTheFormStores(t *testing.T) {
	server := newFakeSMTPServer(t)
	host, port := server.hostPort(t)
	config := map[string]any{
		"host": host, "port": float64(port), "from": "alerts@example.test",
		"to": `ops@example.test, "Night, Team" <night@example.test>,`, "use_tls": "false",
	}
	sender := SMTPSender{}
	if err := sender.Validate(config); err != nil {
		t.Fatal(err)
	}
	if err := sender.Send(t.Context(), config, domain.AlertContext{MonitorName: "api", Status: domain.StatusDown}); err != nil {
		t.Fatal(err)
	}
	messages := server.received()
	if len(messages) != 1 || strings.Join(messages[0].To, " ") != "ops@example.test night@example.test" {
		t.Fatalf("received %+v", messages)
	}
	config["use_tls"] = "true"
	if err := sender.Send(t.Context(), config, domain.AlertContext{MonitorName: "api", Status: domain.StatusDown}); err == nil {
		t.Error("a server without encryption got a message although TLS is on")
	}
}

func TestSMTPRetriesWhatTheServerMayAcceptLater(t *testing.T) {
	for answer, retry := range map[string]bool{
		"451 4.7.1 greylisted, unauthorized for now": true,
		"550 5.7.1 invalid sender rate":              true,
		"535 5.7.8 credentials refused":              false,
	} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			text := textproto.NewConn(conn)
			_ = text.PrintfLine("220 test")
			_, _ = text.ReadLine()
			_ = text.PrintfLine("250 test")
			_, _ = text.ReadLine()
			_ = text.PrintfLine("%s", answer)
			_, _ = text.ReadLine()
		}()
		config := map[string]any{"host": "127.0.0.1", "port": listener.Addr().(*net.TCPAddr).Port, "from": "a@example.test", "to": "b@example.test", "tls": false}
		err = (SMTPSender{}).Send(t.Context(), config, domain.AlertContext{MonitorName: "api", Status: domain.StatusDown})
		if code, got := services.ClassifyDeliveryError(err); err == nil || got != retry {
			t.Errorf("%q: %s, retry = %t, want %t (%v)", answer, code, got, retry, err)
		}
	}
}
