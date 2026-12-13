package mcp

import (
	"encoding/json"
	"time"
)

// Canonical JSON schema from the signed ECS 381dba1 receiver.
const (
	ecsSummaryTool   = "ecs_namespace_summary"
	ecsSummaryOutput = "7f87797654570d0f3f225a1d2fc6f7617c4e622cf4d36ecc281972c1b0b04dce"
)

// ecsSummary is the Phoenix-owned wire shape. Never include namespace or
// bucket names, raw error messages, SDK content blocks or upstream links.
type ecsSummary struct {
	Source         string     `json:"source"`
	TraceID        string     `json:"trace_id"`
	ObservedAt     *time.Time `json:"observed_at"`
	MeteredAt      *time.Time `json:"metered_at"`
	PollOK         bool       `json:"poll_ok"`
	InventoryOK    bool       `json:"inventory_ok"`
	Complete       bool       `json:"complete"`
	UsedBytes      *int64     `json:"used_bytes"`
	QuotaBytes     *int64     `json:"quota_bytes"`
	BucketCount    *int64     `json:"bucket_count"`
	AtQuotaBuckets *int64     `json:"at_quota_buckets"`
	StaleBuckets   *int64     `json:"stale_buckets"`
}

func projectECSSummary(data []byte, id, traceID string, now time.Time) (ecsSummary, error) {
	var in struct {
		PolledAt       *time.Time `json:"polled_at"`
		MeteredAt      *time.Time `json:"namespace_uptodate_till"`
		PollOK         *bool      `json:"poll_ok"`
		InventoryOK    *bool      `json:"inventory_ok"`
		StaleAfter     *int64     `json:"stale_after_seconds"`
		UsedBytes      *int64     `json:"namespace_used_bytes"`
		QuotaBytes     *int64     `json:"namespace_quota_bytes"`
		BucketCount    *int64     `json:"bucket_count"`
		AtQuotaBuckets *int64     `json:"at_quota_buckets"`
		StaleBuckets   *int64     `json:"stale_buckets"`
	}
	if err := json.Unmarshal(data, &in); err != nil || in.PolledAt == nil || in.PollOK == nil || in.InventoryOK == nil || in.StaleAfter == nil || *in.StaleAfter < 0 || in.UsedBytes == nil || in.BucketCount == nil || in.AtQuotaBuckets == nil || in.StaleBuckets == nil {
		return ecsSummary{}, errExtensionUnavailable
	}
	for _, n := range []*int64{in.UsedBytes, in.QuotaBytes, in.BucketCount, in.AtQuotaBuckets, in.StaleBuckets} {
		if n != nil && *n < 0 {
			return ecsSummary{}, errExtensionUnavailable
		}
	}
	out := ecsSummary{Source: id, TraceID: traceID, PollOK: *in.PollOK, InventoryOK: *in.InventoryOK}
	if !in.PolledAt.IsZero() {
		out.ObservedAt = new(in.PolledAt.UTC())
		out.QuotaBytes = in.QuotaBytes
		if out.InventoryOK {
			out.BucketCount, out.AtQuotaBuckets, out.StaleBuckets = in.BucketCount, in.AtQuotaBuckets, in.StaleBuckets
		}
	}
	if in.MeteredAt != nil && !in.MeteredAt.IsZero() {
		out.MeteredAt, out.UsedBytes = new(in.MeteredAt.UTC()), in.UsedBytes
	}
	fresh := func(t *time.Time) bool {
		return t != nil && !t.After(now) && *in.StaleAfter > 0 && now.Sub(*t).Seconds() <= float64(*in.StaleAfter)
	}
	out.Complete = out.PollOK && out.InventoryOK && fresh(out.ObservedAt) && fresh(out.MeteredAt) && *out.StaleBuckets == 0
	return out, nil
}
