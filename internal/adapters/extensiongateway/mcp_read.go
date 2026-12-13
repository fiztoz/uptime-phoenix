package extensiongateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxMCPResponse = 128 << 10

// ConnectReadMCP opens a stateless client to the registered MCP path. It
// cannot inherit a browser credential, negotiate OAuth or follow redirects.
// The caller must verify the live owner grant and choose an approved tool.
func (p *Proxy) ConnectReadMCP(ctx context.Context, userID, keyID int64, traceID string) (*sdk.ClientSession, error) {
	if p.mcp == "" || userID <= 0 || keyID <= 0 {
		return nil, errors.New("extension MCP unavailable")
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "uptime-phoenix-federation", Version: "1"}, nil)
	transport := &sdk.StreamableClientTransport{
		Endpoint: p.mcpTarget.String(), MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: mcpReadTransport{p, Identity{UserID: userID, KeyID: keyID}, traceID}, Timeout: 3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	return client.Connect(ctx, transport, &sdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
}

type mcpReadTransport struct {
	proxy    *Proxy
	identity Identity
	traceID  string
}

func (t mcpReadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.String() != t.proxy.mcpTarget.String() || r.Body == nil || r.ContentLength < 0 || r.ContentLength > t.proxy.bodyLimit {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errors.New("invalid extension MCP request")
	}
	token, err := t.proxy.sign(t.identity, time.Now())
	if err != nil {
		_ = r.Body.Close()
		return nil, err
	}
	out := r.Clone(r.Context())
	out.Host = t.proxy.mcpTarget.Host
	out.Trailer = nil
	out.Header = make(http.Header)
	for _, name := range []string{"Content-Type", "Accept", "MCP-Protocol-Version"} {
		if v := r.Header.Get(name); v != "" {
			out.Header.Set(name, v)
		}
	}
	out.Header.Set("X-Phoenix-Identity", token)
	out.Header.Set("X-Request-ID", t.traceID)
	res, err := t.proxy.handler.Transport.RoundTrip(out)
	if err != nil {
		return nil, errors.New("extension MCP unavailable")
	}
	defer func(body io.ReadCloser) { _ = body.Close() }(res.Body)
	if res.Header.Get("Mcp-Session-Id") != "" || res.StatusCode < 200 || res.StatusCode > 299 || res.ContentLength > maxMCPResponse {
		return nil, errors.New("unexpected extension MCP response")
	}
	// This pilot uses the receiver's JSON mode. No external resources, event
	// streams or server-initiated requests are needed by the unary tool.
	body, err := io.ReadAll(io.LimitReader(res.Body, maxMCPResponse+1))
	if err != nil || len(body) > maxMCPResponse {
		return nil, errors.New("extension MCP response unavailable")
	}
	if len(body) > 0 {
		media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			return nil, errors.New("unexpected extension MCP response type")
		}
		var message struct {
			Version string          `json:"jsonrpc"`
			Method  json.RawMessage `json:"method"`
			ID      json.RawMessage `json:"id"`
			Result  json.RawMessage `json:"result"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(body, &message); err != nil || message.Version != "2.0" || message.Method != nil || message.ID == nil || (message.Result == nil) == (message.Error == nil) {
			return nil, errors.New("unexpected extension MCP message")
		}
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	return res, nil
}
