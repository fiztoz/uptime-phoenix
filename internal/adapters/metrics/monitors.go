package metrics

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// monitorReadTimeout ends a read that Prometheus no longer waits for.
const monitorReadTimeout = 10 * time.Second

type heartbeatSeries struct {
	monitorID int64
	status    string
}

// monitorCollector builds the per-monitor series anew on every scrape. They
// exist for active monitors only, so a deleted, paused or renamed monitor
// leaves nothing behind, and the number of series follows that of the monitors.
type monitorCollector struct {
	status, latency, certDays, heartbeatsTotal, active *prometheus.Desc

	mu         sync.Mutex
	reader     ports.MonitorSampleReader
	heartbeats map[heartbeatSeries]float64
}

func newMonitorCollector() *monitorCollector {
	return &monitorCollector{
		status: prometheus.NewDesc("phoenix_monitor_status",
			"Current status of monitor (0=DOWN,1=UP,2=PENDING,3=MAINTENANCE,4=UNKNOWN)",
			[]string{"monitor_id", "monitor_name", "type"}, nil),
		latency: prometheus.NewDesc("phoenix_monitor_latency_ms",
			"Last check latency in milliseconds, absent when the last check measured none",
			[]string{"monitor_id", "monitor_name"}, nil),
		certDays: prometheus.NewDesc("phoenix_monitor_cert_days_remaining",
			"Days until the TLS certificate expires, as the last check saw it",
			[]string{"monitor_id", "monitor_name"}, nil),
		heartbeatsTotal: prometheus.NewDesc("phoenix_heartbeats_total",
			"Total heartbeats recorded",
			[]string{"monitor_id", "status"}, nil),
		active: prometheus.NewDesc("phoenix_monitors_active",
			"Number of active monitors", nil, nil),
		heartbeats: make(map[heartbeatSeries]float64),
	}
}

func (c *monitorCollector) setReader(reader ports.MonitorSampleReader) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reader = reader
}

func (c *monitorCollector) incHeartbeat(monitorID int64, status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.heartbeats[heartbeatSeries{monitorID, status}]++
}

// Describe implements prometheus.Collector.
func (c *monitorCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{c.status, c.latency, c.certDays, c.heartbeatsTotal, c.active} {
		ch <- desc
	}
}

// Collect implements prometheus.Collector.
func (c *monitorCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	reader := c.reader
	c.mu.Unlock()
	if reader == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), monitorReadTimeout)
	defer cancel()
	samples, err := reader.MonitorSamples(ctx)
	if err != nil {
		// Fails the scrape. Without the series a dashboard would show 0 down.
		ch <- prometheus.NewInvalidMetric(c.status, fmt.Errorf("read monitors: %w", err))
		return
	}

	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	active := make(map[int64]string, len(samples))
	for _, m := range samples {
		id := strconv.FormatInt(m.ID, 10)
		active[m.ID] = id
		name := strings.ToValidUTF8(m.Name, "\uFFFD") // Other labels are refused.
		gauge(c.status, float64(m.Status), id, name, m.Type)
		if m.LatencyMs > 0 {
			gauge(c.latency, float64(m.LatencyMs), id, name)
		}
		if m.CertDays != nil {
			gauge(c.certDays, float64(*m.CertDays), id, name)
		}
	}
	gauge(c.active, float64(len(samples)))

	c.mu.Lock()
	defer c.mu.Unlock()
	for series, count := range c.heartbeats {
		if id, ok := active[series.monitorID]; ok {
			ch <- prometheus.MustNewConstMetric(c.heartbeatsTotal, prometheus.CounterValue, count, id, series.status)
		}
	}
}
