package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// OAuth for external MCP clients is opt-in and off by default. Its settings are
// validated now so that a mistake shows up early, but MCP_OAUTH_ENABLED=true is
// refused until /api/mcp accepts OAuth access tokens: a switch that turned on
// consent and token issuance without that would issue credentials nothing
// accepts.

const (
	// mcpOAuthCleanupInterval paces the enabled-only cleanup loop. One pass
	// removes at most 128 decisions, 128 pending codes and four grants, far
	// more each minute than the admission limits let anyone create.
	mcpOAuthCleanupInterval = time.Minute
	// The client registry is operator configuration, not a database.
	maxMCPOAuthClients      = 64
	maxMCPOAuthClientsBytes = 64 << 10
)

// errMCPOAuthUnavailable is what MCP_OAUTH_ENABLED=true gets in this release.
var errMCPOAuthUnavailable = errors.New("MCP_OAUTH_ENABLED: OAuth for external MCP clients is not available in this release, because /api/mcp does not accept OAuth access tokens yet; unset it or set it to false")

type mcpOAuthClientConfig struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	RedirectURI string `json:"redirect_uri"`
}

// parseMCPOAuthClients reads MCP_OAUTH_CLIENTS: exactly one JSON array of
// pre-registered public clients, each {"id","name","redirect_uri"}. The
// policy validates every value; this only rejects a malformed document.
func parseMCPOAuthClients(raw string) ([]services.MCPOAuthClient, error) {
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
	if len(entries) == 0 || len(entries) > maxMCPOAuthClients {
		return nil, fmt.Errorf("MCP_OAUTH_CLIENTS: must list between 1 and %d clients", maxMCPOAuthClients)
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

// checkMCPOAuthPolicy validates the opt-in configuration as one unit by
// building the real policy from it. Nothing uses that policy in this release.
func checkMCPOAuthPolicy(publicURL, clientsRaw string) error {
	origin, err := mcpOAuthOrigin(publicURL)
	if err != nil {
		return err
	}
	clients, err := parseMCPOAuthClients(clientsRaw)
	if err != nil {
		return err
	}
	if _, err := services.NewMCPOAuthPolicy(origin, clients); err != nil {
		return fmt.Errorf("MCP_OAUTH_CLIENTS: %w", err)
	}
	return nil
}

// validateMCPOAuthConfig checks MCP_OAUTH_CLIENTS whenever it is set, then
// refuses MCP_OAUTH_ENABLED=true for this release.
func validateMCPOAuthConfig(cfg Config) error {
	if !cfg.MCPOAuthEnabled && strings.TrimSpace(cfg.MCPOAuthClients) == "" {
		return nil
	}
	if err := checkMCPOAuthPolicy(cfg.PublicURL, cfg.MCPOAuthClients); err != nil {
		return err
	}
	if cfg.MCPOAuthEnabled {
		return errMCPOAuthUnavailable
	}
	return nil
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
