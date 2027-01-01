package bootstrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// metricsHub is a whole hub, started by Run, as Prometheus sees it.
type metricsHub struct {
	t       *testing.T
	base    string
	session string
	key     string
	done    chan error
}

func startMetricsHub(t *testing.T) *metricsHub {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	h := &metricsHub{t: t, base: "http://" + net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)), done: make(chan error, 1)}
	go func() { h.done <- Run(cfg) }()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		select {
		case err := <-h.done:
			t.Fatalf("hub stopped while starting: %v", err)
		default:
		}
		if resp, err := http.Get(h.base + "/api/health/ready"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return h
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("hub did not become ready")
		}
	}
}

// stop sends the signal that a container runtime sends.
func (h *metricsHub) stop() {
	h.t.Helper()
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		h.t.Fatal(err)
	}
	for range 60 {
		if err := self.Signal(syscall.SIGTERM); err != nil {
			h.t.Fatal(err)
		}
		select {
		case err := <-h.done:
			if err != nil {
				h.t.Fatalf("hub stopped with %v", err)
			}
			return
		case <-time.After(time.Second):
		}
	}
	h.t.Fatal("hub did not stop")
}

func (h *metricsHub) call(method, path, credential string, body, out any) {
	h.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(h.t.Context(), method, h.base+path, bytes.NewReader(raw))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", credential)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode >= 300 {
		h.t.Fatalf("%s %s returned %d %v: %s", method, path, resp.StatusCode, err, text)
	}
	switch out := out.(type) {
	case nil:
	case *string:
		*out = string(text)
	default:
		if err := json.Unmarshal(text, out); err != nil {
			h.t.Fatalf("%s %s: %v: %s", method, path, err, text)
		}
	}
}

// waitForSeries scrapes until every wanted line is there and no line names a
// gone monitor. Checks are counted over the event bus, so they may arrive late.
func (h *metricsHub) waitForSeries(want, gone []string) {
	h.t.Helper()
	var body string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		h.call(http.MethodGet, "/metrics", "ApiKey "+h.key, nil, &body)
		complete := true
		for _, line := range want {
			complete = complete && strings.Contains(body, line+"\n")
		}
		for _, text := range gone {
			complete = complete && !strings.Contains(body, text)
		}
		if complete {
			return
		}
	}
	var seen []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "phoenix_monitor") || strings.HasPrefix(line, "phoenix_heartbeats") {
			seen = append(seen, line)
		}
	}
	h.t.Fatalf("/metrics shows\n%s\nwant\n%s\nand nothing of %q", strings.Join(seen, "\n"), strings.Join(want, "\n"), gone)
}

// The process with the API answers Prometheus. It must know the monitors that
// were checked before it started, and forget those that are no longer checked.
func TestMetricsEndpointShowsMonitorState(t *testing.T) {
	// Run listens for this signal itself. Here it only keeps a late or early
	// one from ending the test process.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"MODE": "api", "HOST": "127.0.0.1", "PORT": port, "LOG_LEVEL": "error",
		"DB_ENGINE":          "sqlite",
		"DB_DSN":             "file:" + filepath.Join(t.TempDir(), "hub.db") + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)",
		"JWT_SECRET":         strings.Repeat("metrics-endpoint-test-", 3),
		"BOOTSTRAP_USERNAME": "admin", "BOOTSTRAP_PASSWORD": "Password123",
	} {
		t.Setenv(name, value)
	}

	hub := startMetricsHub(t)
	var login struct {
		Token string `json:"token"`
	}
	hub.call(http.MethodPost, "/api/auth/login", "", map[string]any{"username": "admin", "password": "Password123"}, &login)
	hub.session = "Bearer " + login.Token
	var created struct {
		Key string `json:"key"`
	}
	hub.call(http.MethodPost, "/api/api-keys", hub.session, map[string]any{"name": "prometheus", "scopes": []string{"metrics"}}, &created)
	hub.key = created.Key

	type monitor struct {
		id     int64
		name   string
		config map[string]any
	}
	settings := func(m monitor, active bool) map[string]any {
		return map[string]any{"name": m.name, "type": "push", "active": active, "interval": 3600, "retry_interval": 60, "timeout": 10, "config": m.config}
	}
	create := func(name string) monitor {
		t.Helper()
		m := monitor{name: name, config: map[string]any{"push_token": "token-of-" + name}}
		var got struct {
			ID int64 `json:"id"`
		}
		hub.call(http.MethodPost, "/api/monitors", hub.session, settings(m, true), &got)
		m.id = got.ID
		return m
	}
	push := func(m monitor, status string, ping int) {
		t.Helper()
		hub.call(http.MethodPost, fmt.Sprintf("/api/push/token-of-%s", m.name), "", map[string]any{"status": status, "ping": ping}, nil)
	}
	status := func(m monitor, value int) string {
		return fmt.Sprintf(`phoenix_monitor_status{monitor_id="%d",monitor_name="%s",type="push"} %d`, m.id, m.name, value)
	}
	latency := func(m monitor, value int) string {
		return fmt.Sprintf(`phoenix_monitor_latency_ms{monitor_id="%d",monitor_name="%s"} %d`, m.id, m.name, value)
	}
	count := func(m monitor, status string, value int) string {
		return fmt.Sprintf(`phoenix_heartbeats_total{monitor_id="%d",status="%s"} %d`, m.id, status, value)
	}

	broken, healthy, paused := create("broken"), create("healthy"), create("paused")
	push(broken, "down", 42)
	push(healthy, "up", 7)
	push(healthy, "up", 8)
	push(paused, "down", 9)
	hub.waitForSeries([]string{
		status(broken, 0), latency(broken, 42), count(broken, "DOWN", 1),
		status(healthy, 1), latency(healthy, 8), count(healthy, "UP", 2),
		status(paused, 0), "phoenix_monitors_active 3",
	}, nil)

	hub.call(http.MethodPut, fmt.Sprintf("/api/monitors/%d", paused.id), hub.session, settings(paused, false), nil)
	hub.waitForSeries([]string{status(broken, 0), status(healthy, 1), "phoenix_monitors_active 2"}, []string{`"paused"`, fmt.Sprintf(`monitor_id="%d"`, paused.id)})

	hub.stop()
	key := hub.key
	hub = startMetricsHub(t)
	hub.key, hub.session = key, "Bearer "+login.Token
	hub.waitForSeries([]string{status(broken, 0), latency(broken, 42), status(healthy, 1), "phoenix_monitors_active 2"}, []string{`"paused"`})

	hub.call(http.MethodDelete, fmt.Sprintf("/api/monitors/%d", broken.id), hub.session, nil, nil)
	hub.waitForSeries([]string{status(healthy, 1), "phoenix_monitors_active 1"}, []string{`"broken"`})
	hub.stop()
}
