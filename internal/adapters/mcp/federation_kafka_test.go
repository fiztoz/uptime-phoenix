package mcp

import (
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"testing"
	"time"
)

// Captured from tools/list on Kafka 204891a with a signed read identity.
const kafkaOutputFixture = `{"additionalProperties":false,"properties":{"clusters":{"items":{"additionalProperties":false,"properties":{"cluster":{"type":"string"},"cluster_id":{"type":"string"},"confirmed_over":{"type":"integer"},"growth_confirmed":{"type":"integer"},"last_error":{"type":"string"},"metadata_unavailable":{"type":"boolean"},"poll_ok":{"type":"boolean"},"polled_at":{"type":"string"},"replica_confirmed":{"type":"integer"},"size_incomplete":{"type":"boolean"},"skew_confirmed":{"type":"boolean"},"storage_error":{"type":"string"},"topics":{"type":"integer"},"total_bytes":{"type":"integer"}},"required":["cluster","cluster_id","polled_at","poll_ok","last_error","storage_error","size_incomplete","metadata_unavailable","total_bytes","topics","confirmed_over","growth_confirmed","replica_confirmed","skew_confirmed"],"type":"object"},"type":["null","array"]},"stale_after_seconds":{"type":"integer"}},"required":["clusters","stale_after_seconds"],"type":"object"}`

func TestKafkaFederationProjection(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Second)
	type row map[string]any
	cluster := func(changes row) row {
		r := row{"polled_at": fresh, "poll_ok": true, "size_incomplete": false, "metadata_unavailable": false, "total_bytes": int64(30), "topics": int64(2)}
		maps.Copy(r, changes)
		return r
	}
	for _, tc := range []struct {
		name          string
		rows          []row
		fresh, sizes  int
		topicRows     int
		bytes, topics *int64
		wantError     bool
	}{
		{name: "empty", rows: []row{}},
		{name: "cold", rows: []row{cluster(row{"polled_at": time.Time{}, "poll_ok": false})}},
		{name: "stale", rows: []row{cluster(nil), cluster(row{"polled_at": now.Add(-time.Hour)})}, fresh: 1, sizes: 1, topicRows: 1},
		{name: "failed poll", rows: []row{cluster(nil), cluster(row{"poll_ok": false})}, fresh: 1, sizes: 1, topicRows: 1},
		{name: "future", rows: []row{cluster(row{"polled_at": now.Add(time.Second)})}},
		{name: "partial size", rows: []row{cluster(nil), cluster(row{"size_incomplete": true})}, fresh: 2, sizes: 1, topicRows: 1},
		{name: "partial metadata", rows: []row{cluster(nil), cluster(row{"metadata_unavailable": true})}, fresh: 2, sizes: 2, topicRows: 1, bytes: new(int64(60))},
		{name: "complete", rows: []row{cluster(nil), cluster(row{"polled_at": now, "total_bytes": 50, "topics": 3})}, fresh: 2, sizes: 2, topicRows: 2, bytes: new(int64(80)), topics: new(int64(5))},
		{name: "observed zero", rows: []row{cluster(row{"total_bytes": 0, "topics": 0})}, fresh: 1, sizes: 1, topicRows: 1, bytes: new(int64(0)), topics: new(int64(0))},
		{name: "missing rows", wantError: true},
		{name: "missing poll flag", rows: []row{cluster(row{"poll_ok": nil})}, wantError: true},
		{name: "negative", rows: []row{cluster(row{"topics": -1})}, wantError: true},
		{name: "overflow", rows: []row{cluster(nil), cluster(row{"total_bytes": int64(math.MaxInt64)})}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"clusters": tc.rows, "stale_after_seconds": 60})
			if err != nil {
				t.Fatal(err)
			}
			got, err := projectKafkaSummary(raw, "queue", "fixture", now)
			if (err != nil) != tc.wantError {
				t.Fatalf("unexpected projection error: %v", err)
			}
			if tc.wantError {
				return
			}
			if got.ConfiguredClusters != len(tc.rows) || got.FreshClusters != tc.fresh || got.StorageCoveredClusters != tc.sizes || got.TopicsCoveredClusters != tc.topicRows || !reflect.DeepEqual(got.TotalBytes, tc.bytes) || !reflect.DeepEqual(got.Topics, tc.topics) || got.Complete != (tc.topics != nil) {
				t.Fatalf("incorrect aggregate evidence: %+v", got)
			}
			if tc.fresh == 0 && (got.OldestFreshPollAt != nil || got.NewestFreshPollAt != nil) {
				t.Fatal("invented a poll time")
			}
			if tc.name == "complete" && (!got.OldestFreshPollAt.Equal(fresh) || !got.NewestFreshPollAt.Equal(now)) {
				t.Fatal("poll time range does not cover both clusters")
			}
		})
	}
}
