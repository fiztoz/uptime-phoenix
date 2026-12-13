package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/extensiongateway"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/middleware"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// These are canonical JSON SHA-256 hashes of the two schemas returned by the
// signed ECS 381dba1 receiver. A schema change is a new review, not a fallback.
const (
	ecsSummaryTool   = "ecs_namespace_summary"
	ecsSummaryInput  = "cd1a463c46d6264134447db17a8c3c7abe5b9a2488c6d759fea66da1f96b133e"
	ecsSummaryOutput = "7f87797654570d0f3f225a1d2fc6f7617c4e622cf4d36ecc281972c1b0b04dce"
)

var errECSUnavailable = errors.New("ECS summary unavailable")

// ECSFederation permits one reviewed read for one registered extension.
type ECSFederation struct {
	id      string
	name    string
	gateway *extensiongateway.Proxy
	slots   chan struct{}
}

// NewECSFederation returns nil for a disabled or invalid pilot configuration.
func NewECSFederation(id string, gateway *extensiongateway.Proxy) *ECSFederation {
	name := "ext__" + id + "__" + ecsSummaryTool
	if !domain.ValidExtensionID(id) || len(name) > 64 || gateway == nil || gateway.MCPPath() == "" {
		return nil
	}
	return &ECSFederation{id: id, name: name, gateway: gateway, slots: make(chan struct{}, 2)}
}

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

func (r *Reads) registerECSFederation(s *sdk.Server, p principal) {
	f := r.ECSFederation
	if f == nil || r.Access == nil || p.Key == nil || !domain.APIKeyHasScope(p.Key.Scopes, "mcp") || !domain.APIKeyExtensionLevel(p.Key.Scopes, f.id).AtLeast(domain.ExtensionRead) {
		return
	}
	readTool(s, f.name, "Read the configured ECS namespace's storage usage, quota, freshness, and bucket counts. No bucket names or errors are included.", func(ctx context.Context, _ struct{}) (ecsSummary, error) {
		return f.read(ctx, r.Access, p, true)
	})
	// Keep core discovery usable if the receiver is down or changed. No cross-
	// caller discovery/result cache; verify the live schema again on invocation.
	s.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			res, err := next(ctx, method, req)
			if method != "tools/list" || err != nil {
				return res, err
			}
			if list, ok := res.(*sdk.ListToolsResult); ok && slices.ContainsFunc(list.Tools, func(t *sdk.Tool) bool { return t.Name == f.name }) {
				if _, err := f.read(services.WithLiveAccess(ctx), r.Access, p, false); err != nil {
					list.Tools = slices.DeleteFunc(slices.Clone(list.Tools), func(t *sdk.Tool) bool { return t.Name == f.name })
				}
			}
			return res, err
		}
	})
}

func (f *ECSFederation) authorized(ctx context.Context, access *services.AccessService, p principal) bool {
	if p.Key == nil || !middleware.RecheckMCPExtensionKey(ctx, f.id) {
		return false
	}
	level, err := access.ExtensionLevel(ctx, p.UserID, f.id)
	return err == nil && level.AtLeast(domain.ExtensionRead)
}

func (f *ECSFederation) read(ctx context.Context, access *services.AccessService, p principal, execute bool) (view ecsSummary, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	select {
	case f.slots <- struct{}{}:
		defer func() { <-f.slots }()
	default:
		return view, errECSUnavailable
	}
	if !f.authorized(ctx, access, p) {
		return view, errDenied
	}
	trace, err := uuid.NewRandom()
	if err != nil {
		return view, errECSUnavailable
	}
	traceID := trace.String()
	started := time.Now()
	var size int
	if execute {
		defer func() {
			slog.InfoContext(ctx, "MCP extension read", "user_id", p.UserID, "key_id", p.Key.ID, "extension_id", f.id,
				"tool", f.name, "trace_id", traceID, "success", err == nil, "duration_ms", time.Since(started).Milliseconds(), "response_bytes", size)
		}()
	}
	cs, err := f.gateway.ConnectReadMCP(ctx, p.UserID, p.Key.ID, traceID)
	if err != nil {
		return view, errECSUnavailable
	}
	defer func() { _ = cs.Close() }()
	if !matchesECSSummary(ctx, cs) {
		return view, errECSUnavailable
	}
	// The grant or key can change while the receiver is answering tools/list.
	if !f.authorized(ctx, access, p) {
		return view, errDenied
	}
	if !execute {
		return view, nil
	}
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: ecsSummaryTool, Arguments: struct{}{}})
	if err != nil || res == nil || res.IsError || res.NeedsInput() {
		return view, errECSUnavailable
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return view, errECSUnavailable
	}
	size = len(raw)
	return projectECSSummary(raw, f.id, traceID, time.Now().UTC())
}

func matchesECSSummary(ctx context.Context, cs *sdk.ClientSession) bool {
	list, err := cs.ListTools(ctx, nil)
	if err != nil || list == nil || list.NextCursor != "" {
		return false
	}
	matches := 0
	for _, tool := range list.Tools {
		if tool == nil || tool.Name != ecsSummaryTool {
			continue
		}
		if !sameSchema(tool.InputSchema, ecsSummaryInput) || !sameSchema(tool.OutputSchema, ecsSummaryOutput) || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			return false
		}
		matches++
	}
	return matches == 1
}

func sameSchema(schema any, fingerprint string) bool {
	data, err := json.Marshal(schema)
	return err == nil && fmt.Sprintf("%x", sha256.Sum256(data)) == fingerprint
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
		return ecsSummary{}, errECSUnavailable
	}
	for _, n := range []*int64{in.UsedBytes, in.QuotaBytes, in.BucketCount, in.AtQuotaBuckets, in.StaleBuckets} {
		if n != nil && *n < 0 {
			return ecsSummary{}, errECSUnavailable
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
