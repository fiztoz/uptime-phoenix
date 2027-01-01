package ws

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestMarshalWireEvent_MonitorUpdate(t *testing.T) {
	m := &domain.Monitor{
		ID:        1,
		Name:      "Example",
		Owner:     "Platform on-call",
		Type:      "http",
		Active:    true,
		Interval:  10,
		Timeout:   30,
		Config:    map[string]any{"url": "https://example.com"},
		CreatedAt: time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC),
	}
	data, err := marshalWireEvent(ports.Event{Type: EventMonitorUpdate, Payload: m})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["type"] != EventMonitorUpdate {
		t.Errorf("type = %v, want %q", got["type"], EventMonitorUpdate)
	}
	payload, ok := got["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload type = %T", got["payload"])
	}
	if payload["id"] != float64(1) {
		t.Errorf("id = %v, want 1", payload["id"])
	}
	if payload["name"] != "Example" {
		t.Errorf("name = %v", payload["name"])
	}
	if payload["owner"] != "Platform on-call" {
		t.Errorf("owner = %v", payload["owner"])
	}
	if payload["status"] != "pending" {
		t.Errorf("status = %v, want pending", payload["status"])
	}
	if payload["target"] != "https://example.com" {
		t.Errorf("target = %v", payload["target"])
	}
	if payload["interval"] != float64(10) {
		t.Errorf("interval = %v, want 10", payload["interval"])
	}
	if payload["timeout"] != float64(30) {
		t.Errorf("timeout = %v, want 30", payload["timeout"])
	}
}

func TestMonitorTarget_S3UsesEndpointAndBucket(t *testing.T) {
	target := monitorTarget("s3", map[string]any{
		"endpoint":   "http://minio:9000",
		"bucket":     "my_backup_bucket",
		"access_key": "AKIA",
		"secret_key": "super-secret",
	})
	if target != "http://minio:9000/my_backup_bucket" {
		t.Fatalf("target = %q", target)
	}
	if strings.Contains(target, "secret") || strings.Contains(target, "AKIA") {
		t.Fatalf("target leaked credentials: %q", target)
	}
}

func TestMonitorTarget_RabbitMQRedactsUserinfo(t *testing.T) {
	target := monitorTarget("rabbitmq", map[string]any{"url": "amqp://monitor:secret@rabbitmq.internal:5672/%2F"})
	if target != "amqp://rabbitmq.internal:5672/%2F" {
		t.Fatalf("target = %q, want redacted URL", target)
	}
}

func TestMarshalWireEvent_HeartbeatOverallSurvivesRedisShape(t *testing.T) {
	overall := domain.StatusUnknown
	pub := domain.HeartbeatPublication{
		Heartbeat: &domain.Heartbeat{
			MonitorID: 7,
			Status:    domain.StatusUp,
			Time:      time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC),
			Ping:      12,
			Msg:       "ok",
		},
		Overall:           &overall,
		ProjectionVersion: 4,
	}
	direct, err := marshalWireEvent(ports.Event{Type: EventHeartbeat, Payload: pub})
	if err != nil {
		t.Fatal(err)
	}
	assertOverall(t, direct, "up", "unknown")

	raw, err := json.Marshal(ports.Event{Type: EventHeartbeat, Payload: pub})
	if err != nil {
		t.Fatal(err)
	}
	var round ports.Event
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatal(err)
	}
	again, err := marshalWireEvent(round)
	if err != nil {
		t.Fatal(err)
	}
	assertOverall(t, again, "up", "unknown")
}

func assertOverall(t *testing.T, data []byte, status, overall string) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	payload, ok := got["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload type %T", got["payload"])
	}
	if payload["status"] != status || payload["overall_status"] != overall || payload["projection_version"] != float64(4) {
		t.Fatalf("payload = %v", payload)
	}
}

func TestMarshalWireEvent_MonitorList(t *testing.T) {
	monitors := []*domain.Monitor{
		{ID: 1, Name: "A", Type: "http", Config: map[string]any{"url": "https://a.test"}},
		{ID: 2, Name: "B", Type: "ping", Config: map[string]any{"hostname": "1.1.1.1"}},
	}
	data, err := marshalWireEvent(ports.Event{Type: EventMonitorList, Payload: monitors})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	payload, ok := got["payload"].([]any)
	if !ok {
		t.Fatalf("payload type = %T", got["payload"])
	}
	if len(payload) != 2 {
		t.Errorf("len(payload) = %d, want 2", len(payload))
	}
}

// Paused means that checks are off. A maintenance window is a status of its own,
// with its own pill and filter in the web app.
func TestMarshalWireEvent_MaintenanceIsNotPaused(t *testing.T) {
	maintenance := domain.StatusMaintenance
	for name, ev := range map[string]ports.Event{
		"heartbeat": {Type: EventHeartbeat, Payload: domain.HeartbeatPublication{
			Heartbeat: &domain.Heartbeat{MonitorID: 7, Status: maintenance},
			Overall:   &maintenance,
		}},
		"status change": {Type: EventStatusChange, Payload: map[string]any{
			"monitor_id": int64(7), "old_status": domain.StatusUp, "new_status": maintenance,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := marshalWireEvent(ev)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Payload["status"] != "maintenance" {
				t.Fatalf("payload = %v; want status maintenance", got.Payload)
			}
			if overall, ok := got.Payload["overall_status"]; ok && overall != "maintenance" {
				t.Fatalf("overall_status = %v; want maintenance", overall)
			}
		})
	}
}
