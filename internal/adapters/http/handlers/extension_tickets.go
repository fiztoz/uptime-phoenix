package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

const ticketMode = "ticket-v1"

var ticketBasePath = regexp.MustCompile(`^(/[A-Za-z0-9_-]+)+$`)

func ticketPathAllowed(path string) bool {
	if !ticketBasePath.MatchString(path) {
		return false
	}
	first := strings.SplitN(path[1:], "/", 2)[0]
	switch first {
	case "api", "ws", "dashboard", "insights", "monitors", "alerts", "notifications", "escalation-policies", "maintenance", "status-pages", "incidents", "backup", "settings", "login", "docs", "extensions", "_app":
		return false
	}
	return true
}

// ConfigureTicketLaunches validates the private, opt-in registration before serving a request.
// Existing ingress-only catalogs require no keys or public URL.
func (h *ExtensionHandlers) ConfigureTicketLaunches(raw, publicOrigin, secretsDir string, store ports.ExtensionLaunchStore, trusted []netip.Prefix) (bool, error) {
	var entries []extensionEntry
	if json.Unmarshal([]byte(raw), &entries) != nil {
		return false, nil //nolint:nilerr // Preserve the legacy empty-catalog behavior; there are no registered receivers.
	}
	hasTickets := false
	for _, e := range entries {
		switch e.ConfiguredMode {
		case "", "ingress":
		case ticketMode:
			hasTickets = true
		default:
			return false, fmt.Errorf("unknown launch mode for extension %q", e.ID)
		}
	}
	if !hasTickets {
		return false, nil
	}
	origin, err := url.Parse(publicOrigin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.Path != "" && origin.Path != "/" || origin.RawQuery != "" || origin.Fragment != "" || origin.ForceQuery || (publicOrigin != "https://"+origin.Host && publicOrigin != "https://"+origin.Host+"/") {
		return false, errors.New("ticket-v1 requires PUBLIC_URL to be an HTTPS origin")
	}
	originPath := "https://" + origin.Host
	ids := make(map[string]bool)
	var paths []string
	launcher := services.NewExtensionLauncher(store)
	for _, entry := range entries {
		path := strings.TrimRight(strings.TrimSpace(entry.Path), "/")
		id := strings.TrimSpace(entry.ID)
		if ids[id] {
			return false, fmt.Errorf("duplicate extension id %q", entry.ID)
		}
		ids[id] = true
		for _, seen := range paths {
			if seen == path || strings.HasPrefix(seen, path+"/") || strings.HasPrefix(path, seen+"/") {
				return false, errors.New("overlapping extension launch paths")
			}
		}
		paths = append(paths, path)
		if entry.ConfiguredMode != ticketMode {
			continue
		}
		if strings.TrimSpace(entry.UIToken) != "" || !domain.ValidExtensionID(entry.ID) || strings.TrimSpace(entry.Title) == "" || !ticketPathAllowed(entry.Path) {
			return false, fmt.Errorf("invalid ticket registration for %q", entry.ID)
		}
		keys := make([]string, 0, 2)
		for _, file := range []string{"current", "previous"} {
			key, err := os.ReadFile(filepath.Join(secretsDir, entry.ID, file))
			if file == "previous" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return false, fmt.Errorf("read %s receiver key for %q: %w", file, entry.ID, err)
			}
			keys = append(keys, strings.TrimSuffix(strings.TrimSuffix(string(key), "\n"), "\r"))
		}
		if err := launcher.Register(entry.ID, originPath+entry.Path+"/session", keys); err != nil {
			return false, fmt.Errorf("configure receiver %q: %w", entry.ID, err)
		}
	}
	h.launcher = launcher
	h.launchOrigin = originPath
	h.trustedProxies = trusted
	return true, nil
}

func (h *ExtensionHandlers) ticketTLS(r *http.Request) bool {
	return trustedHTTPS(r, h.trustedProxies)
}

// trustedHTTPS honors forwarded protocol only from a configured direct peer.
func trustedHTTPS(r *http.Request, trustedProxies []netip.Prefix) bool {
	if r.TLS != nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || len(r.Header.Values("X-Forwarded-Proto")) != 1 || r.Header.Get("X-Forwarded-Proto") != "https" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, prefix := range trustedProxies {
		if prefix.Contains(addr.Unmap()) {
			return true
		}
	}
	return false
}

// IssueTicket returns a single dashboard ticket to the authenticated Phoenix SPA.
func (h *ExtensionHandlers) IssueTicket(c echo.Context) error {
	if h.launcher == nil {
		return c.NoContent(http.StatusNotFound)
	}
	id := c.Param("id")
	userID, ok := userIDFromContext(c)
	if !ok {
		return c.NoContent(http.StatusUnauthorized)
	}
	r := c.Request()
	if !h.ticketTLS(r) || len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != h.launchOrigin || r.URL.RawQuery != "" {
		return c.NoContent(http.StatusForbidden)
	}
	for _, item := range h.items {
		if item.ID != id || item.LaunchMode != ticketMode {
			continue
		}
		ticket, err := h.launcher.Issue(r.Context(), id, userID)
		if errors.Is(err, domain.ErrUnauthorized) {
			return c.NoContent(http.StatusForbidden)
		}
		if err != nil {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return c.JSON(http.StatusOK, map[string]string{"ticket": ticket, "action": item.Path + "/session"})
	}
	return c.NoContent(http.StatusNotFound)
}

// RedeemTicket accepts only independent receiver credentials. Browser and API sessions have no authority here.
func (h *ExtensionHandlers) RedeemTicket(c echo.Context) error {
	if h.launcher == nil {
		return c.NoContent(http.StatusNotFound)
	}
	r := c.Request()
	if !h.ticketTLS(r) || len(r.Header.Values("Origin")) != 0 || r.URL.RawQuery != "" {
		return c.NoContent(http.StatusForbidden)
	}
	kind, key, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	id, valid := h.launcher.Receiver(key)
	if len(r.Header.Values("Authorization")) != 1 || !ok || !strings.EqualFold(kind, "Bearer") || !valid {
		return c.NoContent(http.StatusUnauthorized)
	}
	content, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || content != "application/json" {
		return c.NoContent(http.StatusUnsupportedMediaType)
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Response(), r.Body, 512))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return c.NoContent(http.StatusBadRequest)
	}
	if token, err := decoder.Token(); err != nil || token != "ticket" {
		return c.NoContent(http.StatusBadRequest)
	}
	var ticket string
	if err := decoder.Decode(&ticket); err != nil {
		return c.NoContent(http.StatusBadRequest)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return c.NoContent(http.StatusBadRequest)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return c.NoContent(http.StatusBadRequest)
	}
	uid, err := h.launcher.Redeem(r.Context(), id, ticket)
	if errors.Is(err, ports.ErrNotFound) {
		return c.NoContent(http.StatusBadRequest)
	}
	if err != nil {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	return c.JSON(http.StatusOK, map[string]any{"aud": id, "sub": strconv.FormatInt(uid, 10), "scope": "dashboard:read", "session_ttl_seconds": 300})
}
