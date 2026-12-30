// Package mcp exposes authorized Phoenix reads through the Model Context Protocol.
package mcp

import (
	"bytes"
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

// principal is exactly one of: a session (neither Key nor OAuth), an API key,
// or an external OAuth client. An OAuth principal is not a session with a
// missing key: it gets read tools only, scoped live by AccessService.
type principal struct {
	UserID int64
	Key    *domain.APIKeyPrincipal
	OAuth  *handlers.MCPOAuthCaller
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
	// Automation is the enrolled-key side of write access (L01). It must be
	// set whenever enrollments can exist: a key that was ever enrolled never
	// receives the older direct admin tools. AutomationEnabled additionally
	// registers the proposal tools; it is off unless MCP_AUTOMATION_ENABLED.
	Automation        *services.AutomationProposals
	AutomationEnabled bool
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
			Instructions: "Paused monitors do not run checks. Maintenance suppresses alerts while checks continue. Uptime is the percentage of UP checks among all recorded non-maintenance checks, or, for a monitor checked from several regions, the percentage of time its overall status was up. Paused time without checks contributes no observations. A null uptime means there were no eligible observations.",
		})
		registerMonitors(r.Context(), s, reads, p)
		registerCatalog(r.Context(), s, reads, p)
		// Stateless mode builds this server per request, so a demoted admin or a
		// reconfigured key loses the mutation tools on the next tools/list or
		// tools/call without any cached claim being trusted.
		if reads.canAdminister(r.Context(), p) {
			registerAdmin(s, reads, p)
		}
		// An enrolled key can only prepare plans that its owner approves.
		if reads.canPropose(r.Context(), p) {
			registerAutomation(s, reads, p)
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
				audit := []any{"user_id", p.UserID, "key_id", p.keyID(), "tool", name, "success", !failed}
				if p.OAuth != nil {
					audit = append(audit, "grant_id", p.OAuth.GrantID, "client_id", p.OAuth.ClientID)
				}
				slog.InfoContext(ctx, "MCP tool call", audit...)
				return result, err
			}
		})
		reads.registerFederation(r.Context(), s, p)
		return s
	}, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 1 << 20})
	protected := http.NewCrossOriginProtection().Handler(handler)
	return func(c echo.Context) error {
		p, ok := callerPrincipal(c)
		if !ok {
			return echo.NewHTTPError(http.StatusUnauthorized)
		}
		r := c.Request()
		r = r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
		if p.OAuth == nil {
			protected.ServeHTTP(c.Response(), r)
			return nil
		}
		// A refresh or revocation can supersede the token while the tools run.
		// Hold the whole response and release it only if the token is still
		// current. Stateless JSON mode writes one body per request, never a stream.
		held := &heldResponse{header: http.Header{}}
		protected.ServeHTTP(held, r)
		if err := p.OAuth.Recheck(r.Context()); err != nil {
			if errors.Is(err, services.ErrMCPOAuthGrant) {
				return c.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
			}
			return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
		}
		held.release(c.Response())
		return nil
	}
}

// consented returns what the owner added to a connected app's read access.
func (p principal) consented() domain.MCPOAuthPermissions {
	if p.OAuth == nil {
		return domain.MCPOAuthPermissions{}
	}
	permissions, _ := domain.ParseMCPOAuthScope(p.OAuth.Scope)
	return permissions
}

// callerPrincipal resolves exactly one credential kind from the middleware.
func callerPrincipal(c echo.Context) (principal, bool) {
	if caller, ok := c.Get(handlers.ContextMCPOAuthKey).(handlers.MCPOAuthCaller); ok {
		if c.Get(handlers.ContextUserIDKey) != nil || c.Get(handlers.ContextAPIKeyKey) != nil || caller.UserID <= 0 || caller.Recheck == nil {
			return principal{}, false
		}
		return principal{UserID: caller.UserID, OAuth: &caller}, true
	}
	id, ok := c.Get(handlers.ContextUserIDKey).(int64)
	if !ok || id <= 0 {
		return principal{}, false
	}
	p := principal{UserID: id}
	if key, ok := c.Get(handlers.ContextAPIKeyKey).(domain.APIKeyPrincipal); ok {
		p.Key = &key
	}
	return p, true
}

// heldResponse buffers one complete MCP response until it may be released.
type heldResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (h *heldResponse) Header() http.Header { return h.header }

func (h *heldResponse) WriteHeader(status int) {
	if h.status == 0 {
		h.status = status
	}
}

func (h *heldResponse) Write(b []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	return h.body.Write(b)
}

// Flush is a no-op: nothing leaves before the recheck.
func (h *heldResponse) Flush() {}

func (h *heldResponse) release(w http.ResponseWriter) {
	for k, v := range h.header {
		w.Header()[k] = v
	}
	if h.status == 0 {
		h.status = http.StatusOK
	}
	w.WriteHeader(h.status)
	_, _ = w.Write(h.body.Bytes())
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
