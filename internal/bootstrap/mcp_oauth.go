package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/uptrace/bun"

	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	repo "github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// OAuth for external MCP clients is opt-in and off by default. Its settings are
// validated whenever they are set, so a mistake shows up before anyone depends
// on them. MCP_OAUTH_ENABLED=true mounts authorization, consent, token,
// discovery and Connected Applications, and lets /api/mcp accept the access
// tokens they issue, all from one policy.

const (
	// mcpOAuthCleanupInterval paces the enabled-only cleanup loop. One pass
	// removes at most 128 decisions, 128 pending codes and four grants, far
	// more each minute than the admission limits let anyone create.
	mcpOAuthCleanupInterval = time.Minute
	// The client registry is operator configuration, not a database.
	maxMCPOAuthClients      = 64
	maxMCPOAuthClientsBytes = 64 << 10
)

// errMCPOAuthNeedsProxy refuses an enabled configuration that could never
// work. Phoenix does not terminate TLS itself, and every OAuth route requires
// HTTPS, which it can only see through a trusted proxy's X-Forwarded-Proto.
var errMCPOAuthNeedsProxy = errors.New("MCP_OAUTH_ENABLED: OAuth requires TRUSTED_PROXY_CIDRS to list the HTTPS proxy in front of Phoenix, because every OAuth route requires HTTPS and Phoenix does not terminate TLS itself")

type mcpOAuthClientConfig struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	RedirectURI string `json:"redirect_uri"`
}

// parseMCPOAuthClients reads MCP_OAUTH_CLIENTS: nothing, or exactly one JSON array
// of pre-registered public clients, each {"id","name","redirect_uri"}. The
// policy validates every value; this only rejects a malformed document.
func parseMCPOAuthClients(raw string) ([]services.MCPOAuthClient, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if len(raw) > maxMCPOAuthClientsBytes {
		return nil, fmt.Errorf("MCP_OAUTH_CLIENTS: larger than %d bytes", maxMCPOAuthClientsBytes)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var entries []*mcpOAuthClientConfig
	if err := dec.Decode(&entries); err != nil {
		return nil, fmt.Errorf("MCP_OAUTH_CLIENTS: must be a JSON array of {\"id\",\"name\",\"redirect_uri\"}: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("MCP_OAUTH_CLIENTS: unexpected data after the JSON array")
	}
	if entries == nil || len(entries) > maxMCPOAuthClients {
		return nil, fmt.Errorf("MCP_OAUTH_CLIENTS: must be an array of at most %d clients", maxMCPOAuthClients)
	}
	clients := make([]services.MCPOAuthClient, 0, len(entries))
	for i, e := range entries {
		if e == nil {
			return nil, fmt.Errorf("MCP_OAUTH_CLIENTS: entry %d is null", i)
		}
		clients = append(clients, services.MCPOAuthClient{ID: e.ID, Name: e.Name, RedirectURI: e.RedirectURI})
	}
	return clients, nil
}

// mcpOAuthOrigin derives the OAuth issuer and MCP audience origin from
// PUBLIC_URL. It must be HTTPS with no path, query, fragment or credentials.
// The host is lowercased and a default :443 dropped, so it compares equal to
// the Host a browser or client actually sends.
func mcpOAuthOrigin(publicURL string) (string, error) {
	const want = "MCP OAuth requires PUBLIC_URL to be an https origin such as https://phoenix.example.com, with no path"
	u, err := url.Parse(strings.TrimSpace(publicURL))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New(want)
	}
	host := strings.ToLower(u.Host)
	if h, port, err := net.SplitHostPort(host); err == nil && port == "443" {
		host = h
		if strings.Contains(h, ":") {
			host = "[" + h + "]"
		}
	}
	return "https://" + host, nil
}

// mcpOAuthPolicy builds the one policy every OAuth component shares, from
// PUBLIC_URL and MCP_OAUTH_CLIENTS validated as a unit.
func mcpOAuthPolicy(publicURL, clientsRaw string, knownApps bool) (*services.MCPOAuthPolicy, error) {
	origin, err := mcpOAuthOrigin(publicURL)
	if err != nil {
		return nil, err
	}
	clients, err := parseMCPOAuthClients(clientsRaw)
	if err != nil {
		return nil, err
	}
	policy, err := services.NewMCPOAuthPolicy(origin, clients)
	if err != nil {
		return nil, fmt.Errorf("MCP_OAUTH_CLIENTS: %w", err)
	}
	if knownApps {
		policy = policy.WithKnownApps()
	}
	return policy, nil
}

// validateMCPOAuthConfig checks MCP_OAUTH_CLIENTS whenever it is set. Enabling
// OAuth also needs a trusted HTTPS proxy, without which every route refuses.
func validateMCPOAuthConfig(cfg Config) error {
	if !cfg.MCPOAuthEnabled && strings.TrimSpace(cfg.MCPOAuthClients) == "" {
		return nil
	}
	if _, err := mcpOAuthPolicy(cfg.PublicURL, cfg.MCPOAuthClients, cfg.MCPOAuthKnownApps); err != nil {
		return err
	}
	if cfg.MCPOAuthEnabled {
		proxies, err := parseTrustedProxyCIDRs(cfg.TrustedProxyCIDRs)
		if err != nil {
			return err
		}
		if len(proxies) == 0 {
			return errMCPOAuthNeedsProxy
		}
	}
	return nil
}

// newMCPOAuthRuntime builds what MCP_OAUTH_ENABLED=true turns on: the bearer
// check /api/mcp uses and the routes that issue its tokens, from one policy
// and one store. The browser handoff key is JWT_SECRET, domain-separated.
func newMCPOAuthRuntime(cfg Config, db *bun.DB, owners *services.AccessService, trusted []netip.Prefix) (*services.MCPOAuthAccess, *httppkg.MCPOAuthRoutes, error) {
	policy, err := mcpOAuthPolicy(cfg.PublicURL, cfg.MCPOAuthClients, cfg.MCPOAuthKnownApps)
	if err != nil {
		return nil, nil, err
	}
	store := repo.NewMCPOAuthStore(db)
	browser, err := services.NewMCPOAuthBrowser(policy, cfg.JWTSecret, store)
	if err != nil {
		return nil, nil, fmt.Errorf("MCP OAuth: %w", err)
	}
	browser.SetOwners(owners)
	access := services.NewMCPOAuthAccess(policy, store)
	routes := &httppkg.MCPOAuthRoutes{
		Browser:      handlers.NewMCPOAuthBrowserHandlers(browser, trusted),
		Token:        handlers.NewMCPOAuthTokenHandlers(services.NewMCPOAuthCodes(policy, store), trusted),
		Discovery:    handlers.NewMCPOAuthDiscoveryHandlers(policy),
		Applications: handlers.NewMCPOAuthApplicationHandlers(access, trusted),
	}
	return access, routes, nil
}

type mcpOAuthPruner interface {
	PruneExpired(ctx context.Context) error
}

type warnLogger interface {
	Warn(msg string, args ...any)
}

// mcpOAuthCleanupLoop removes expired decisions, pending codes and grants once
// per interval until ctx ends. It belongs to the OAuth runtime and must never
// run as an always-on worker. Every replica may run it: each pass is bounded
// and rechecks state and database time as it deletes. A failed pass is logged
// and tried again on the next tick, never in a tight loop.
func mcpOAuthCleanupLoop(ctx context.Context, store mcpOAuthPruner, every time.Duration, log warnLogger) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := store.PruneExpired(ctx); err != nil && ctx.Err() == nil {
				log.Warn("could not prune expired MCP OAuth state", "error", err)
			}
		}
	}
}
