// Package mcp exposes authorized Phoenix reads through the Model Context Protocol.
package mcp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type principal struct {
	UserID int64
	Key    *domain.APIKeyPrincipal
}
type principalKey struct{}

// Reads contains the application services used by read tools.
type Reads struct {
	Investigation *services.InvestigationService
	HealthSummary *services.HealthSummaryService
	Regions       *services.MonitorRegionsService
	Access        *services.AccessService
	Monitors      *services.MonitorService
	Heartbeats    *services.HeartbeatService
	Stats         *services.MonitorStatsService
	Regional      *services.MonitorRegionalService
	Alerts        *services.AlertService
	Federation    *Federation
	CatalogReads
}

// NewHandler uses the caller resolved by SessionOrAPIKey on every HTTP request.
// The SDK owns protocol negotiation and body limits behind the cross-origin guard.
func NewHandler(reads *Reads) echo.HandlerFunc {
	cache := sdk.NewSchemaCache()
	handler := sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		p := r.Context().Value(principalKey{}).(principal)
		s := sdk.NewServer(&sdk.Implementation{Name: "uptime-phoenix", Version: "1"}, &sdk.ServerOptions{
			SchemaCache:  cache,
			Instructions: "Paused monitors do not run checks. Maintenance suppresses alerts while checks continue. Uptime is the percentage of UP checks among all recorded non-maintenance checks. Paused time without checks contributes no observations. A null uptime means there were no eligible observations.",
		})
		registerMonitors(s, reads, p)
		registerCatalog(s, reads, p)
		// Stateless mode builds this server per request, so a demoted admin or a
		// reconfigured key loses the mutation tools on the next tools/list or
		// tools/call without any cached claim being trusted.
		if reads.canAdminister(r.Context(), p) {
			registerAdmin(s, reads, p)
		}
		s.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
			return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
				if method != "tools/call" {
					return next(ctx, method, req)
				}
				ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				result, err := next(ctx, method, req)
				name := "unlisted"
				if args, ok := req.GetParams().(*sdk.CallToolParamsRaw); ok && err == nil && len(args.Name) <= 64 {
					name = args.Name
				}
				failed := err != nil
				if call, ok := result.(*sdk.CallToolResult); ok && call != nil {
					failed = failed || call.IsError
				}
				var keyID int64
				if p.Key != nil {
					keyID = p.Key.ID
				}
				slog.InfoContext(ctx, "MCP tool call", "user_id", p.UserID, "key_id", keyID, "tool", name, "success", !failed)
				return result, err
			}
		})
		reads.registerFederation(r.Context(), s, p)
		return s
	}, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 1 << 20})
	protected := http.NewCrossOriginProtection().Handler(handler)
	return func(c echo.Context) error {
		id, ok := c.Get(handlers.ContextUserIDKey).(int64)
		if !ok || id <= 0 {
			return echo.NewHTTPError(http.StatusUnauthorized)
		}
		p := principal{UserID: id}
		if key, ok := c.Get(handlers.ContextAPIKeyKey).(domain.APIKeyPrincipal); ok {
			p.Key = &key
		}
		r := c.Request()
		protected.ServeHTTP(c.Response(), r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
		return nil
	}
}

var errInvalid = errors.New("invalid tool arguments")
var errDenied = errors.New("permission denied")
var errHidden = errors.New("resource not found")

// readTool keeps domain objects, raw storage errors and implementation details off the wire.
func readTool[T, Out any](s *sdk.Server, name, description string, run func(context.Context, T) (Out, error)) {
	sdk.AddTool(s, &sdk.Tool{Name: name, Description: description, Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}},
		func(ctx context.Context, _ *sdk.CallToolRequest, args T) (*sdk.CallToolResult, Out, error) {
			var zero Out
			value, err := run(services.WithLiveAccess(ctx), args)
			switch {
			case err == nil:
				return nil, value, nil
			case errors.Is(err, errDenied):
				return nil, zero, errDenied
			case errors.Is(err, errInvalid), errors.Is(err, domain.ErrValidation):
				return nil, zero, errInvalid
			case errors.Is(err, errHidden), errors.Is(err, ports.ErrNotFound):
				return nil, zero, errHidden
			default:
				return nil, zero, errors.New("read unavailable")
			}
		})
}
