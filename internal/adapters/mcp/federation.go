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

const noArgsFingerprint = "cd1a463c46d6264134447db17a8c3c7abe5b9a2488c6d759fea66da1f96b133e"

var (
	errExtensionUnavailable = errors.New("extension summary unavailable")
	errExtensionTimeout     = errors.New("extension summary timed out")
)

// FederationTarget is an operator-selected catalog entry, not a caller route.
type FederationTarget struct {
	ID      string
	Gateway *extensiongateway.Proxy
}

// Federation holds the fixed ECS and Kafka summaries with a shared budget.
type Federation struct {
	ecs, kafka *federatedRead
}

type federatedRead struct {
	FederationTarget
	name, tool, output string
	slots              chan struct{}
}

// NewFederation accepts at most one of each reviewed receiver type. An empty
// target disables its tool. A shared ID is ambiguous and disables both.
func NewFederation(ecs, kafka FederationTarget) *Federation {
	if ecs.ID != "" && ecs.ID == kafka.ID {
		slog.Warn("MCP federation disabled: ECS and Kafka target the same extension")
		return nil
	}
	slots := make(chan struct{}, 2)
	selectRead := func(target FederationTarget, tool, output string) *federatedRead {
		if target.ID == "" {
			return nil
		}
		name := "ext__" + target.ID + "__" + tool
		if !domain.ValidExtensionID(target.ID) || len(name) > 64 || target.Gateway == nil || target.Gateway.MCPPath() == "" {
			slog.Warn("MCP federation target not enabled: no valid unique configured MCP gateway", "tool", tool)
			return nil
		}
		return &federatedRead{FederationTarget: target, name: name, tool: tool, output: output, slots: slots}
	}
	f := &Federation{ecs: selectRead(ecs, ecsSummaryTool, ecsSummaryOutput), kafka: selectRead(kafka, kafkaSummaryTool, kafkaSummaryOutput)}
	if f.ecs == nil && f.kafka == nil {
		return nil
	}
	return f
}

func (r *Reads) registerFederation(ctx context.Context, s *sdk.Server, p principal) {
	if r.Federation == nil || r.Access == nil || p.Key == nil || !domain.APIKeyHasScope(p.Key.Scopes, "mcp") {
		return
	}
	registerFederatedSummary(s, r.Access, p, r.Federation.ecs, "Read the configured ECS namespace's storage usage, quota, freshness, and bucket counts. No bucket names or errors are included.", projectECSSummary)
	registerFederatedSummary(s, r.Access, p, r.Federation.kafka, "Read storage totals and poll coverage for the configured Kafka extension. Cluster identities, errors and thresholds are not included.", projectKafkaSummary)
	r.registerInvestigationContext(services.WithLiveAccess(ctx), s, p)
}

func registerFederatedSummary[Out any](s *sdk.Server, access *services.AccessService, p principal, f *federatedRead, description string, project func([]byte, string, string, time.Time) (Out, error)) {
	if f == nil || !domain.APIKeyExtensionLevel(p.Key.Scopes, f.ID).AtLeast(domain.ExtensionRead) {
		return
	}
	readTool(s, f.name, description, func(ctx context.Context, _ struct{}) (Out, error) {
		return readFederatedSummary(ctx, f, access, p, project)
	})
	// No cross-caller discovery/result cache. Check each receiver independently
	// so an unavailable or changed schema does not hide another tool.
	s.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			res, err := next(ctx, method, req)
			if method != "tools/list" || err != nil {
				return res, err
			}
			if list, ok := res.(*sdk.ListToolsResult); ok && slices.ContainsFunc(list.Tools, func(t *sdk.Tool) bool { return t.Name == f.name }) {
				if _, err := readFederatedSummary[Out](services.WithLiveAccess(ctx), f, access, p, nil); err != nil {
					list.Tools = slices.DeleteFunc(slices.Clone(list.Tools), func(t *sdk.Tool) bool { return t.Name == f.name })
				}
			}
			return res, err
		}
	})
}

func (f *federatedRead) authorized(ctx context.Context, access *services.AccessService, p principal) bool {
	if p.Key == nil || !middleware.RecheckMCPExtensionKey(ctx, f.ID) {
		return false
	}
	level, err := access.ExtensionLevel(ctx, p.UserID, f.ID)
	return err == nil && level.AtLeast(domain.ExtensionRead)
}

// A nil projection checks support and authority but does not invoke a tool.
func readFederatedSummary[Out any](ctx context.Context, f *federatedRead, access *services.AccessService, p principal, project func([]byte, string, string, time.Time) (Out, error)) (view Out, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	defer func() {
		if errors.Is(err, errExtensionUnavailable) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errExtensionTimeout
		}
	}()
	select {
	case f.slots <- struct{}{}:
		defer func() { <-f.slots }()
	default:
		return view, errExtensionUnavailable
	}
	if !f.authorized(ctx, access, p) {
		return view, errDenied
	}
	trace, err := uuid.NewRandom()
	if err != nil {
		return view, errExtensionUnavailable
	}
	traceID := trace.String()
	started := time.Now()
	var size int
	if project != nil {
		defer func() {
			slog.InfoContext(ctx, "MCP extension read", "user_id", p.UserID, "key_id", p.Key.ID, "extension_id", f.ID,
				"tool", f.name, "trace_id", traceID, "success", err == nil, "duration_ms", time.Since(started).Milliseconds(), "response_bytes", size)
		}()
	}
	cs, err := f.Gateway.ConnectReadMCP(ctx, p.UserID, p.Key.ID, traceID)
	if err != nil {
		return view, errExtensionUnavailable
	}
	defer func() { _ = cs.Close() }()
	if !f.matches(ctx, cs) {
		return view, errExtensionUnavailable
	}
	// The grant or key can change while the receiver is answering tools/list.
	if !f.authorized(ctx, access, p) {
		return view, errDenied
	}
	if project == nil {
		return view, nil
	}
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: f.tool, Arguments: struct{}{}})
	if err != nil || res == nil || res.IsError || res.NeedsInput() {
		return view, errExtensionUnavailable
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return view, errExtensionUnavailable
	}
	size = len(raw)
	// The key or grant may have changed during tools/call. Keep this check
	// inside the source deadline; a timeout is not evidence of revocation.
	allowed := f.authorized(ctx, access, p)
	if ctx.Err() != nil {
		return view, errExtensionUnavailable
	}
	if !allowed {
		return view, errDenied
	}
	return project(raw, f.ID, traceID, time.Now().UTC())
}

func (f *federatedRead) matches(ctx context.Context, cs *sdk.ClientSession) bool {
	list, err := cs.ListTools(ctx, nil)
	if err != nil || list == nil || list.NextCursor != "" {
		return false
	}
	matches := 0
	for _, tool := range list.Tools {
		if tool == nil || tool.Name != f.tool {
			continue
		}
		if !sameSchema(tool.InputSchema, noArgsFingerprint) || !sameSchema(tool.OutputSchema, f.output) || tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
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
