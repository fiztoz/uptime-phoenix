// Package metrics provides adapters for the ports.MetricsExporter interface.
package metrics

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// PrometheusExporter exposes application metrics in the Prometheus format.
type PrometheusExporter struct {
	registry          *prometheus.Registry
	monitors          *monitorCollector
	notificationsSent *prometheus.CounterVec
	wsConnections     prometheus.Gauge
	busEventsDropped  *prometheus.CounterVec
	wsFramesDropped   prometheus.Counter
	insightsDuration  *prometheus.HistogramVec
	insightsCache     *prometheus.CounterVec
}

// NewPrometheusExporter creates a new Prometheus metrics exporter with its own
// registry, which also carries the usual Go runtime and process metrics.
func NewPrometheusExporter() *PrometheusExporter {
	registry := prometheus.NewRegistry()
	monitors := newMonitorCollector()
	registry.MustRegister(
		monitors,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	factory := promauto.With(registry)
	return &PrometheusExporter{
		registry: registry,
		monitors: monitors,
		insightsDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "phoenix_insights_stage_duration_seconds",
			Help:    "Insights stage latency, including database connection-pool wait",
			Buckets: prometheus.DefBuckets,
		}, []string{"stage"}),
		insightsCache: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "phoenix_insights_cache_total",
			Help: "Insights process-local cache hits, misses and coalesced requests",
		}, []string{"outcome"}),
		notificationsSent: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "phoenix_notifications_sent_total",
			Help: "Total notifications sent by provider",
		}, []string{"provider", "status"}),
		wsConnections: factory.NewGauge(prometheus.GaugeOpts{
			Name: "phoenix_ws_connections_active",
			Help: "Current active WebSocket connections",
		}),
		// Both drop counters exist because these events used to vanish with no log
		// line and no metric: a backlogged WebSocket hub discarded UI events at the
		// bus buffer and again at the per-client buffer, so a lossy install was
		// indistinguishable from a quiet one. Any sustained increase here means
		// clients are NOT seeing the state the database holds.
		busEventsDropped: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "phoenix_eventbus_events_dropped_total",
			Help: "Events discarded because a subscriber's buffer was full",
		}, []string{"event_type"}),
		wsFramesDropped: factory.NewCounter(prometheus.CounterOpts{
			Name: "phoenix_ws_frames_dropped_total",
			Help: "WebSocket frames discarded because a client's send buffer was full",
		}),
	}
}

// SetMonitorReader gives the source of the per-monitor metrics. Without one,
// they are absent from the scrape.
func (p *PrometheusExporter) SetMonitorReader(reader ports.MonitorSampleReader) {
	p.monitors.setReader(reader)
}

// IncHeartbeat counts one recorded check.
func (p *PrometheusExporter) IncHeartbeat(monitorID int64, status string) {
	p.monitors.incHeartbeat(monitorID, status)
}

func (p *PrometheusExporter) IncNotificationSent(provider, status string) {
	p.notificationsSent.WithLabelValues(provider, status).Inc()
}

// SetWSConnectionsActive publishes the live hub client count. The WebSocket
// hub calls this from AddClient/RemoveClient via SetDropMetrics.
func (p *PrometheusExporter) SetWSConnectionsActive(count float64) {
	p.wsConnections.Set(count)
}

// IncBusEventDropped records one event dropped at an EventBus subscriber buffer.
// Satisfies the narrow drop-metrics interfaces in the eventbus package.
func (p *PrometheusExporter) IncBusEventDropped(eventType string) {
	p.busEventsDropped.WithLabelValues(eventType).Inc()
}

// IncWSFrameDropped records one frame dropped at a WebSocket client's buffer.
// Satisfies the narrow drop-metrics interface in the ws package.
func (p *PrometheusExporter) IncWSFrameDropped() {
	p.wsFramesDropped.Inc()
}

// ObserveInsightsStage records one completed read-model stage.
func (p *PrometheusExporter) ObserveInsightsStage(stage string, elapsed time.Duration) {
	p.insightsDuration.WithLabelValues(stage).Observe(elapsed.Seconds())
}

// IncInsightsCache records a hit, miss or shared in-flight calculation.
func (p *PrometheusExporter) IncInsightsCache(outcome string) {
	p.insightsCache.WithLabelValues(outcome).Inc()
}

// Handler returns the Prometheus HTTP handler.
func (p *PrometheusExporter) Handler() (any, error) {
	return promhttp.InstrumentMetricHandler(p.registry, promhttp.HandlerFor(p.registry, promhttp.HandlerOpts{
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
	})), nil
}

// Shutdown stops the metrics exporter.
func (p *PrometheusExporter) Shutdown(ctx context.Context) error {
	return nil
}

// Ensure PrometheusExporter implements MetricsExporter.
var _ ports.MetricsExporter = (*PrometheusExporter)(nil)
var _ ports.InsightsObserver = (*PrometheusExporter)(nil)
