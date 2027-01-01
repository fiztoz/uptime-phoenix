package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type fixedMonitors struct {
	samples []ports.MonitorSample
	err     error
}

func (f *fixedMonitors) MonitorSamples(context.Context) ([]ports.MonitorSample, error) {
	return f.samples, f.err
}

func scrape(t *testing.T, exporter *PrometheusExporter) (int, string) {
	t.Helper()
	handler, err := exporter.Handler()
	if err != nil {
		t.Fatal(err)
	}
	h, ok := handler.(http.Handler)
	if !ok {
		t.Fatalf("Handler returned %T, want http.Handler", handler)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Code, rec.Body.String()
}

// monitorLines returns the per-monitor samples of a scrape.
func monitorLines(body string) []string {
	var lines []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "phoenix_monitor") || strings.HasPrefix(line, "phoenix_heartbeats_total") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestMonitorSeriesFollowTheActiveMonitors(t *testing.T) {
	exporter := NewPrometheusExporter()
	days := 12
	monitors := &fixedMonitors{samples: []ports.MonitorSample{
		{ID: 1, Name: "web", Type: "http", Status: domain.StatusDown, LatencyMs: 42, CertDays: &days},
		{ID: 2, Name: "job \xff", Type: "push", Status: domain.StatusUnknown},
	}}
	exporter.SetMonitorReader(monitors)
	exporter.IncHeartbeat(1, "DOWN")
	exporter.IncHeartbeat(1, "DOWN")
	exporter.IncHeartbeat(3, "UP") // Paused or deleted.

	expect := func(want ...string) {
		t.Helper()
		code, body := scrape(t, exporter)
		if code != http.StatusOK {
			t.Fatalf("scrape returned %d: %s", code, body)
		}
		got := strings.Join(monitorLines(body), "\n")
		if got != strings.Join(want, "\n") {
			t.Fatalf("monitor series:\n%s\n\nwant:\n%s", got, strings.Join(want, "\n"))
		}
		if !strings.Contains(body, "\ngo_goroutines ") {
			t.Error("the Go runtime metrics are gone")
		}
	}
	expect(
		`phoenix_heartbeats_total{monitor_id="1",status="DOWN"} 2`,
		`phoenix_monitor_cert_days_remaining{monitor_id="1",monitor_name="web"} 12`,
		`phoenix_monitor_latency_ms{monitor_id="1",monitor_name="web"} 42`,
		`phoenix_monitor_status{monitor_id="1",monitor_name="web",type="http"} 0`,
		`phoenix_monitor_status{monitor_id="2",monitor_name="job `+"\uFFFD"+`",type="push"} 4`,
		`phoenix_monitors_active 2`,
	)

	// A renamed monitor keeps one series, and the other one was paused.
	monitors.samples = []ports.MonitorSample{{ID: 1, Name: "shop", Type: "http", Status: domain.StatusUp}}
	expect(
		`phoenix_heartbeats_total{monitor_id="1",status="DOWN"} 2`,
		`phoenix_monitor_status{monitor_id="1",monitor_name="shop",type="http"} 1`,
		`phoenix_monitors_active 1`,
	)
	monitors.samples = nil
	expect(`phoenix_monitors_active 0`)
}

func TestUnreadableMonitorsFailTheScrape(t *testing.T) {
	exporter := NewPrometheusExporter()
	exporter.SetMonitorReader(&fixedMonitors{err: errors.New("database is gone")})
	if code, body := scrape(t, exporter); code != http.StatusInternalServerError {
		t.Fatalf("scrape returned %d, want an error and not 0 monitors down: %s", code, body)
	}
}

// The shipped dashboard must not ask for a metric that nobody exposes.
func TestDashboardUsesExposedMetrics(t *testing.T) {
	dashboard, err := os.ReadFile("../../../deploy/grafana/dashboards/phoenix-overview.json")
	if err != nil {
		t.Fatal(err)
	}
	exporter := NewPrometheusExporter()
	exporter.SetMonitorReader(&fixedMonitors{samples: []ports.MonitorSample{{ID: 1, Name: "web", Type: "http", LatencyMs: 1}}})
	exporter.IncHeartbeat(1, "DOWN")
	_, body := scrape(t, exporter)
	queries := regexp.MustCompile(`"expr": ".*"`).FindAllString(string(dashboard), -1)
	if len(queries) == 0 {
		t.Fatal("no queries found in the dashboard")
	}
	metric := regexp.MustCompile(`phoenix_\w+`)
	for _, expr := range queries {
		for _, name := range metric.FindAllString(expr, -1) {
			if !strings.Contains(body, "\n"+name+" ") && !strings.Contains(body, "\n"+name+"{") {
				t.Errorf("%s: %s is not exposed", expr, name)
			}
		}
	}
}
