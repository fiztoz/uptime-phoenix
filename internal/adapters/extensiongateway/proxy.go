// Package extensiongateway forwards authorized programmatic requests to a registered extension.
package extensiongateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const defaultBodyLimit = 10 << 20

var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// Config identifies a chart-registered Service in the release namespace.
type Config struct {
	Service         string `json:"service"`
	Namespace       string `json:"namespace"`
	Port            int    `json:"port"`
	MCPPath         string `json:"mcpPath"`
	MaxRequestBytes int64  `json:"maxRequestBytes"`
}

// Identity contains only the owner, kind and effective grant approved by Phoenix.
type Identity struct {
	UserID int64
	KeyID  int64
	Write  bool
}

// Proxy is bound to one extension and one upstream for its lifetime.
type Proxy struct {
	id        string
	secret    []byte
	mcp       string
	mcpTarget url.URL
	bodyLimit int64
	handler   *httputil.ReverseProxy
}

type callContext struct {
	token     string
	path      string
	requestID string
	clientIP  string
}
type callContextKey struct{}

func cleanPath(s string) bool {
	return strings.HasPrefix(s, "/") && path.Clean(s) == s && !strings.ContainsAny(s, "\\%?#\r\n") && !strings.HasSuffix(s, "/")
}

// New prepares a proxy for a fixed Service. A nil transport uses a bounded direct connection.
func New(id, base string, cfg Config, secret string, transport http.RoundTripper) (*Proxy, error) {
	if !dnsLabel.MatchString(id) || !dnsLabel.MatchString(cfg.Service) || !dnsLabel.MatchString(cfg.Namespace) || cfg.Port < 1 || cfg.Port > 65535 || !cleanPath(base) {
		return nil, errors.New("invalid extension gateway target")
	}
	if len(secret) < 32 {
		return nil, errors.New("extension gateway identity key must be at least 32 bytes")
	}
	if cfg.MCPPath != "" && (!cleanPath(cfg.MCPPath) || strings.HasPrefix(cfg.MCPPath, "/api/")) {
		return nil, errors.New("invalid extension MCP path")
	}
	if cfg.MaxRequestBytes == 0 {
		cfg.MaxRequestBytes = defaultBodyLimit
	}
	if cfg.MaxRequestBytes < 1 || cfg.MaxRequestBytes > 64<<20 {
		return nil, errors.New("extension request body limit must be between 1 byte and 64 MiB")
	}
	if transport == nil {
		dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
		transport = &http.Transport{
			DialContext:            dialer.DialContext,
			ResponseHeaderTimeout:  30 * time.Second,
			IdleConnTimeout:        90 * time.Second,
			MaxIdleConnsPerHost:    8,
			MaxResponseHeaderBytes: 1 << 20,
		}
	}
	target := url.URL{Scheme: "http", Host: net.JoinHostPort(cfg.Service+"."+cfg.Namespace+".svc", strconv.Itoa(cfg.Port))}
	p := &Proxy{id: id, mcp: cfg.MCPPath, secret: []byte(secret), bodyLimit: cfg.MaxRequestBytes}
	p.mcpTarget = target
	p.mcpTarget.Path = base + cfg.MCPPath
	p.handler = &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			call := pr.In.Context().Value(callContextKey{}).(callContext)
			pr.SetURL(&target)
			pr.Out.URL.Path = base + call.path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
			headers := pr.Out.Header
			pr.Out.Header = make(http.Header)
			for name, values := range headers {
				lower := strings.ToLower(name)
				if lower == "accept" || lower == "content-type" || lower == "last-event-id" || strings.HasPrefix(lower, "mcp-") {
					pr.Out.Header[name] = append([]string(nil), values...)
				}
			}
			pr.Out.Header.Set("X-Phoenix-Identity", call.token)
			pr.Out.Header.Set("X-Request-ID", call.requestID)
			if ip := net.ParseIP(call.clientIP); ip != nil {
				pr.Out.Header.Set("X-Forwarded-For", ip.String())
			}
		},
		ModifyResponse: programmaticResponse,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "extension unavailable", http.StatusBadGateway)
		},
	}
	return p, nil
}

// MCPPath is the endpoint that can authorize a read-only MCP POST.
func (p *Proxy) MCPPath() string { return p.mcp }

// RequiredWrite classifies a clean programmatic path and HTTP method.
func (p *Proxy) RequiredWrite(method, suffix string) (write bool, allowed bool) {
	if !cleanPath(suffix) {
		return false, false
	}
	if p.mcp != "" && suffix == p.mcp {
		return false, method == http.MethodPost || method == http.MethodGet
	}
	if suffix != "/api/v1" && !strings.HasPrefix(suffix, "/api/v1/") {
		return false, false
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		return false, true
	case http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete:
		return true, true
	default:
		return false, false
	}
}

func programmaticResponse(res *http.Response) error {
	if res.StatusCode < 200 || (res.StatusCode >= 300 && res.StatusCode < 400) {
		return errors.New("upstream redirected a programmatic request")
	}
	media, _, mediaErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusNoContent && res.ContentLength != 0 && (res.Request == nil || res.Request.Method != http.MethodHead) {
		jsonType := media == "application/json" || (strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json"))
		if mediaErr != nil || (!jsonType && media != "text/plain" && media != "text/event-stream") {
			return errors.New("unexpected response type")
		}
	}
	safe := make(http.Header)
	for name, values := range res.Header {
		n := strings.ToLower(name)
		if n == "content-type" || n == "retry-after" || n == "allow" || strings.HasPrefix(n, "mcp-") {
			safe[name] = values
		}
	}
	safe.Set("Cache-Control", "no-store")
	if media == "text/event-stream" && mediaErr == nil {
		// Split web and Ingress Nginx buffer proxy responses by default.
		safe.Set("X-Accel-Buffering", "no")
	}
	safe.Set("X-Content-Type-Options", "nosniff")
	safe.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	res.Header = safe
	res.Trailer = nil
	return nil
}

// Serve forwards one authorized request. It validates the entire bounded request body before contacting the extension.
func (p *Proxy) Serve(w http.ResponseWriter, r *http.Request, suffix, requestID, clientIP string, identity Identity) {
	write, allowed := p.RequiredWrite(r.Method, suffix)
	if !allowed {
		http.NotFound(w, r)
		return
	}
	if identity.UserID <= 0 || (write && !identity.Write) {
		http.Error(w, "insufficient extension access", http.StatusForbidden)
		return
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		http.Error(w, "unsupported request encoding", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > p.bodyLimit {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	r = r.Clone(ctx)
	r.Trailer = nil
	r.TransferEncoding = nil
	if r.Body != nil && r.Body != http.NoBody {
		// Enforce the same end-to-end budget while waiting for inbound body bytes.
		controller := http.NewResponseController(w)
		deadline, _ := ctx.Deadline()
		if err := controller.SetReadDeadline(deadline); err == nil {
			defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
		}
		inbound := r.Body
		stopClose := context.AfterFunc(ctx, func() { _ = inbound.Close() })
		body, err := io.ReadAll(http.MaxBytesReader(w, inbound, p.bodyLimit))
		stopClose()
		if err != nil {
			var limit *http.MaxBytesError
			var timeout net.Error
			if ctx.Err() != nil || (errors.As(err, &timeout) && timeout.Timeout()) {
				http.Error(w, "request body timed out", http.StatusRequestTimeout)
			} else if errors.As(err, &limit) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "unreadable request body", http.StatusBadRequest)
			}
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	token, err := p.sign(identity, time.Now())
	if err != nil {
		http.Error(w, "extension identity unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx = context.WithValue(ctx, callContextKey{}, callContext{token, suffix, requestID, clientIP})
	p.handler.ServeHTTP(w, r.WithContext(ctx))
}

func (p *Proxy) sign(identity Identity, now time.Time) (string, error) {
	scope := "read"
	if identity.Write {
		scope = "read write"
	}
	kind := "session"
	if identity.KeyID != 0 {
		kind = "api_key"
	}
	claims := jwt.MapClaims{
		"iss":   "uptime-phoenix",
		"aud":   p.id,
		"sub":   strconv.FormatInt(identity.UserID, 10),
		"kind":  kind,
		"scope": scope,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Minute).Unix(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(p.secret)
}

// LogCall records programmatic access without request bodies, credentials, or query strings.
func (p *Proxy) LogCall(identity Identity, method, suffix string, status int, elapsed time.Duration) {
	slog.Info("extension API call", "extension", p.id, "user_id", identity.UserID, "api_key_id", identity.KeyID, "method", method, "path", suffix, "status", status, "duration_ms", elapsed.Milliseconds())
}

// ValidRequestPath checks both representations before the transport normalizes the path.
func ValidRequestPath(suffix, escaped string) bool {
	return cleanPath(suffix) && !strings.Contains(strings.ToLower(escaped), "%2f")
}
