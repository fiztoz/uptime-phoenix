package mcp

import (
	"encoding/json"
	"math"
	"time"
)

// Canonical JSON schema from the signed Kafka 204891a receiver.
const (
	kafkaSummaryTool   = "kafka_clusters_summary"
	kafkaSummaryOutput = "b6da2bf07e4578060d1446c5bd70bb3ca9d6d35113e9d413d279bcadb993a5e7"
)

// kafkaSummary aggregates only complete evidence. It contains no individual
// cluster/broker/topic identity, raw error, threshold values or free text.
type kafkaSummary struct {
	Source                 string     `json:"source"`
	TraceID                string     `json:"trace_id"`
	ConfiguredClusters     int        `json:"configured_clusters"`
	FreshClusters          int        `json:"fresh_clusters"`
	StorageCoveredClusters int        `json:"storage_covered_clusters"`
	TopicsCoveredClusters  int        `json:"topics_covered_clusters"`
	OldestFreshPollAt      *time.Time `json:"oldest_fresh_poll_at"`
	NewestFreshPollAt      *time.Time `json:"newest_fresh_poll_at"`
	TotalBytes             *int64     `json:"total_bytes"`
	Topics                 *int64     `json:"topics"`
	Complete               bool       `json:"complete"`
}

func projectKafkaSummary(data []byte, id, traceID string, now time.Time) (kafkaSummary, error) {
	var in struct {
		Clusters []struct {
			PolledAt            *time.Time `json:"polled_at"`
			PollOK              *bool      `json:"poll_ok"`
			SizeIncomplete      *bool      `json:"size_incomplete"`
			MetadataUnavailable *bool      `json:"metadata_unavailable"`
			TotalBytes          *int64     `json:"total_bytes"`
			Topics              *int64     `json:"topics"`
		} `json:"clusters"`
		StaleAfter *int64 `json:"stale_after_seconds"`
	}
	if err := json.Unmarshal(data, &in); err != nil || in.Clusters == nil || in.StaleAfter == nil || *in.StaleAfter < 0 {
		return kafkaSummary{}, errExtensionUnavailable
	}
	out := kafkaSummary{Source: id, TraceID: traceID, ConfiguredClusters: len(in.Clusters)}
	var bytes, topics int64
	for _, row := range in.Clusters {
		if row.PolledAt == nil || row.PollOK == nil || row.SizeIncomplete == nil || row.MetadataUnavailable == nil || row.TotalBytes == nil || row.Topics == nil || *row.TotalBytes < 0 || *row.Topics < 0 {
			return kafkaSummary{}, errExtensionUnavailable
		}
		at := row.PolledAt.UTC()
		if !*row.PollOK || at.IsZero() || at.After(now) || *in.StaleAfter == 0 || now.Sub(at).Seconds() > float64(*in.StaleAfter) {
			continue
		}
		out.FreshClusters++
		if out.OldestFreshPollAt == nil || at.Before(*out.OldestFreshPollAt) {
			out.OldestFreshPollAt = new(at)
		}
		if out.NewestFreshPollAt == nil || at.After(*out.NewestFreshPollAt) {
			out.NewestFreshPollAt = new(at)
		}
		if *row.SizeIncomplete {
			continue
		}
		if *row.TotalBytes > math.MaxInt64-bytes {
			return kafkaSummary{}, errExtensionUnavailable
		}
		out.StorageCoveredClusters++
		bytes += *row.TotalBytes
		// Kafka keeps previous topic rows after an incomplete size or metadata
		// poll. Only count topics from fully observed current inventories.
		if *row.MetadataUnavailable {
			continue
		}
		if *row.Topics > math.MaxInt64-topics {
			return kafkaSummary{}, errExtensionUnavailable
		}
		out.TopicsCoveredClusters++
		topics += *row.Topics
	}
	if out.ConfiguredClusters > 0 && out.StorageCoveredClusters == out.ConfiguredClusters {
		out.TotalBytes = new(bytes)
	}
	out.Complete = out.ConfiguredClusters > 0 && out.TopicsCoveredClusters == out.ConfiguredClusters
	if out.Complete {
		out.Topics = new(topics)
	}
	return out, nil
}
