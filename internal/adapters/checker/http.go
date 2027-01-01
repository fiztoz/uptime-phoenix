package checker

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/netguard"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// HTTPChecker performs HTTP(s) health checks with status code, keyword, and JSON query assertions.
type HTTPChecker struct{}

func init() { Register(HTTPChecker{}) }

func (HTTPChecker) Type() string { return "http" }

// Validate checks that url is present, parseable, and has an http/https scheme.
func (HTTPChecker) Validate(config map[string]any) error {
	rawURL, ok := config["url"].(string)
	if !ok || rawURL == "" {
		return fmt.Errorf("url is required and must be a string")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("url is not valid: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("url must have a host")
	}
	if err := validateJSONAssertion(config); err != nil {
		return err
	}
	if strict, set := config["treat_cross_host_redirect_as_down"]; set {
		if _, ok := strict.(bool); !ok {
			return fmt.Errorf("treat_cross_host_redirect_as_down must be true or false")
		}
	}
	if pattern, ok := config["keyword_regex"].(string); ok && pattern != "" {
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("keyword_regex is not a valid regular expression: %w", err)
		}
	}
	return nil
}

const (
	jsonQuerySyntaxGJSON    = "gjson"
	jsonQuerySyntaxJSONPath = "jsonpath"

	jsonOperatorExists      = "exists"
	jsonOperatorHasValue    = "has_value"
	jsonOperatorNotExists   = "not_exists"
	jsonOperatorEquals      = "equals"
	jsonOperatorNotEquals   = "not_equals"
	jsonOperatorContains    = "contains"
	jsonOperatorNotContains = "not_contains"
)

// validateJSONAssertion checks the optional response-body assertion without
// requiring callers that only use status codes or keywords to configure one.
func validateJSONAssertion(config map[string]any) error {
	jsonQuery, _ := config["json_query"].(string)
	if strings.TrimSpace(jsonQuery) == "" {
		operator, _ := config["json_operator"].(string)
		expected, _ := config["expected_value"].(string)
		if (operator != "" && operator != jsonOperatorExists) || expected != "" {
			return fmt.Errorf("json_query is required when a JSON comparison is configured")
		}
		return nil
	}

	if _, err := jsonAssertionPath(config, jsonQuery); err != nil {
		return err
	}

	operator := jsonAssertionOperator(config)
	switch operator {
	case jsonOperatorExists, jsonOperatorHasValue, jsonOperatorNotExists:
		return nil
	case jsonOperatorEquals, jsonOperatorNotEquals, jsonOperatorContains, jsonOperatorNotContains:
		expected, ok := config["expected_value"].(string)
		if !ok || expected == "" {
			return fmt.Errorf("expected_value is required when json_operator is %q", operator)
		}
		return nil
	default:
		return fmt.Errorf("unsupported json_operator %q", operator)
	}
}

// jsonAssertionPath returns the GJSON path used by the checker. Existing
// monitors default to native GJSON; JSONPath input is translated without
// adding a second query engine to the runtime.
func jsonAssertionPath(config map[string]any, query string) (string, error) {
	syntax, _ := config["json_query_syntax"].(string)
	syntax = strings.ToLower(strings.TrimSpace(syntax))
	switch syntax {
	case "", jsonQuerySyntaxGJSON:
		return query, nil
	case jsonQuerySyntaxJSONPath:
		path, err := jsonPathToGJSON(query)
		if err != nil {
			return "", fmt.Errorf("invalid JSONPath query: %w", err)
		}
		return path, nil
	default:
		return "", fmt.Errorf("unsupported json_query_syntax %q", syntax)
	}
}

// jsonPathToGJSON translates the deterministic JSONPath subset that has a
// direct GJSON equivalent: root ($), dot/bracket child names, array indexes,
// and array wildcards ([*]). Filters, recursive descent, unions, and slices
// are rejected instead of being evaluated with different semantics.
func jsonPathToGJSON(query string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" || query[0] != '$' {
		return "", fmt.Errorf("query must start with $")
	}
	if query == "$" {
		return "@this", nil
	}

	segments := make([]string, 0, 4)
	for i := 1; i < len(query); {
		switch query[i] {
		case '.':
			i++
			if i >= len(query) {
				return "", fmt.Errorf("member name is missing after dot")
			}
			if query[i] == '.' {
				return "", fmt.Errorf("recursive descent is not supported")
			}
			start := i
			for i < len(query) && query[i] != '.' && query[i] != '[' {
				i++
			}
			name := query[start:i]
			if name == "" {
				return "", fmt.Errorf("member name is empty")
			}
			if name == "*" {
				return "", fmt.Errorf("object wildcards are not supported; use [*] for arrays")
			}
			segments = append(segments, escapeGJSONPathKey(name))
		case '[':
			segment, next, err := parseJSONPathBracket(query, i)
			if err != nil {
				return "", err
			}
			segments = append(segments, segment)
			i = next
		default:
			return "", fmt.Errorf("expected dot or bracket at character %d", i+1)
		}
	}
	if len(segments) == 0 {
		return "@this", nil
	}
	return strings.Join(segments, "."), nil
}

func parseJSONPathBracket(query string, start int) (string, int, error) {
	i := start + 1
	for i < len(query) && isJSONPathSpace(query[i]) {
		i++
	}
	if i >= len(query) {
		return "", 0, fmt.Errorf("unterminated bracket at character %d", start+1)
	}

	if query[i] == '*' {
		i++
		for i < len(query) && isJSONPathSpace(query[i]) {
			i++
		}
		if i >= len(query) || query[i] != ']' {
			return "", 0, fmt.Errorf("array wildcard must be written as [*]")
		}
		return "#", i + 1, nil
	}

	if query[i] == '\'' || query[i] == '"' {
		name, next, err := parseJSONPathQuotedName(query, i)
		if err != nil {
			return "", 0, err
		}
		i = next
		for i < len(query) && isJSONPathSpace(query[i]) {
			i++
		}
		if i >= len(query) || query[i] != ']' {
			return "", 0, fmt.Errorf("quoted member selector must contain one name")
		}
		return escapeGJSONPathKey(name), i + 1, nil
	}

	indexStart := i
	if query[i] == '-' {
		return "", 0, fmt.Errorf("negative array indexes are not supported")
	}
	for i < len(query) && query[i] >= '0' && query[i] <= '9' {
		i++
	}
	if i == indexStart {
		return "", 0, fmt.Errorf("filters, unions, and slices are not supported")
	}
	index := query[indexStart:i]
	for i < len(query) && isJSONPathSpace(query[i]) {
		i++
	}
	if i >= len(query) || query[i] != ']' {
		return "", 0, fmt.Errorf("array index must contain one non-negative integer")
	}
	return index, i + 1, nil
}

func parseJSONPathQuotedName(query string, start int) (string, int, error) {
	quote := query[start]
	var name strings.Builder
	for i := start + 1; i < len(query); i++ {
		if query[i] == quote {
			return name.String(), i + 1, nil
		}
		if query[i] != '\\' {
			name.WriteByte(query[i])
			continue
		}
		i++
		if i >= len(query) {
			return "", 0, fmt.Errorf("unterminated escape in quoted member name")
		}
		switch query[i] {
		case '\\', '/', '\'', '"':
			name.WriteByte(query[i])
		case 'b':
			name.WriteByte('\b')
		case 'f':
			name.WriteByte('\f')
		case 'n':
			name.WriteByte('\n')
		case 'r':
			name.WriteByte('\r')
		case 't':
			name.WriteByte('\t')
		default:
			return "", 0, fmt.Errorf("unsupported escape \\%c in quoted member name", query[i])
		}
	}
	return "", 0, fmt.Errorf("unterminated quoted member name")
}

func escapeGJSONPathKey(key string) string {
	var escaped strings.Builder
	for _, r := range key {
		switch r {
		case '\\', '.', '*', '?', '#', '|', '@', '!', '[', ']', '{', '}', '(', ')':
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	return escaped.String()
}

func isJSONPathSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

// jsonAssertionOperator preserves the original path-existence behavior while
// honoring expected_value from older Uptime Kuma imports as an equality check.
func jsonAssertionOperator(config map[string]any) string {
	operator, _ := config["json_operator"].(string)
	operator = strings.TrimSpace(operator)
	if operator != "" {
		return operator
	}
	if expected, ok := config["expected_value"].(string); ok && expected != "" {
		return jsonOperatorEquals
	}
	return jsonOperatorExists
}

// buildHTTPClient builds the *http.Client used for a single check: redirect
// policy from follow_redirects, transport routed through the monitor's
// configured proxy (if any — see buildProxyTransport), and TLS verification
// skipping from tls_ignore. Every transport is guarded by the outbound policy
// of the monitor's owner (netguard.ForContext).
//
// Each check has its own transport. With a connection of an earlier check, it would not
// notice that the name no longer resolves, that new connections fail or that the
// certificate has expired. The caller closes the idle connections after the check.
func buildHTTPClient(ctx context.Context, config map[string]any) (*http.Client, error) {
	policy := netguard.ForContext(ctx)
	client := &http.Client{}
	if follow, ok := config["follow_redirects"].(bool); ok && !follow {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	transport, err := buildProxyTransport(policy, config)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		transport = policy.Transport()
	}
	// This also closes a connection that is still busy when the check ends, for example
	// with a canceled HTTP/2 request.
	transport.IdleConnTimeout = time.Second
	if ignore, ok := config["tls_ignore"].(bool); ok && ignore {
		// Operator opt-in per monitor (Monitor.TLSIgnore / config tls_ignore).
		// Verification is skipped only when the operator explicitly enables it
		// for broken/self-signed targets. Handshake still runs so resp.TLS
		// peer certs remain available for tls_days_remaining / tls_issuer.
		transport.TLSClientConfig = operatorTLSIgnoreConfig()
	}
	client.Transport = transport
	return client, nil
}

// buildProxyTransport inspects the "_proxy" config fragment injected by the
// scheduler (see internal/adapters/scheduler/proxy_resolver.go — a checker
// only ever receives a config map, never the monitor, so it cannot resolve
// a proxy itself) and returns an *http.Transport routed through it.
// Returns (nil, nil) when no proxy is configured for this check.
//
// http, https and socks5 proxies all use net/http's native proxy support. The
// netguard proxyGuard requires restricted targets to be IP literals so a proxy
// cannot replace the checked DNS answer; trusted targets retain proxy-side DNS.
// socks4 is rejected: ProxyService already refuses to store a socks4 proxy, so
// reaching that branch here would indicate a data inconsistency.
func buildProxyTransport(policy *netguard.Policy, config map[string]any) (*http.Transport, error) {
	raw, ok := config["_proxy"].(map[string]any)
	if !ok || raw == nil {
		return nil, nil
	}
	protocol, _ := raw["protocol"].(string)
	host, _ := raw["host"].(string)
	if host == "" {
		return nil, nil
	}
	port := intFromAny(raw["port"])

	var userInfo *url.Userinfo
	if authEnabled, _ := raw["auth"].(bool); authEnabled {
		username, _ := raw["username"].(string)
		password, _ := raw["password"].(string)
		userInfo = url.UserPassword(username, password)
	}
	proxyURL := &url.URL{
		Scheme: protocol,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
		User:   userInfo,
	}
	return policy.ProxyTransport(proxyURL)
}

// intFromAny converts the numeric types that may end up in a config map
// (scheduler-built maps carry Go ints straight through; anything that has
// passed through JSON decodes as float64) into an int, defaulting to 0.
func intFromAny(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// maxSavedResponseBody caps HTTP response bodies stored for notifications /
// heartbeat history when save_body_on_* is enabled. Keeps DB rows and chat
// provider payloads within practical limits (Discord/Telegram ~4 KiB).
const maxSavedResponseBody = 4 * 1024

// Check performs an HTTP health check against the target URL.
// Config fields:
//   - url (required, string) — target URL
//   - method (optional, string, default "GET") — HTTP method
//   - headers (optional, map[string]any) — custom request headers
//   - body (optional, string) — request body
//   - timeout (optional, float64, default 10) — timeout in seconds
//   - accepted_statuscodes (optional, []any of strings) — e.g. ["200-299","301"]
//   - tls_ignore (optional, bool) — skip TLS certificate verification (self-signed / internal CAs)
//   - follow_redirects (optional, bool, default true) — false inspects the first response only
//   - treat_cross_host_redirect_as_down (optional, bool, default false) — DOWN when a redirect leaves the host
//   - keyword (optional, string) — substring to find in response body
//   - json_query (optional, string) — query to evaluate on the response body
//   - json_query_syntax (optional, string) — gjson (default) or jsonpath
//   - json_operator (optional, string) — exists, has_value, not_exists, equals, not_equals, contains, or not_contains
//   - expected_value (optional, string) — comparison value for equals/not_equals/contains/not_contains
//   - auth_method (optional, string) — "none" (default), "basic", "bearer", "oauth2_cc"
//   - auth_username / auth_password (basic)
//   - auth_bearer_token (bearer)
//   - oauth2_token_url / oauth2_client_id / oauth2_client_secret / oauth2_scopes (oauth2 client credentials)
//   - save_body_on_error / save_body_on_success (optional, bool) — append truncated response body to Message
//
// Never returns an error — all failures are returned as StatusDown with the error in Message.
func (HTTPChecker) Check(ctx context.Context, config map[string]any) (ports.CheckResult, error) {
	// Extract and validate url.
	rawURL, _ := config["url"].(string)
	if rawURL == "" {
		return ports.CheckResult{Status: domain.StatusDown, Message: "url is required"}, nil
	}

	// Method: default GET, always uppercase.
	method, _ := config["method"].(string)
	if method == "" {
		method = "GET"
	}
	method = strings.ToUpper(method)

	// Timeout: default 10 seconds, minimum 1 second.
	timeoutSec := 10.0
	if timeoutVal, ok := config["timeout"]; ok {
		if tf, ok := timeoutVal.(float64); ok && tf > 0 {
			timeoutSec = tf
		}
	}
	if timeoutSec < 1 {
		timeoutSec = 1
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()

	// Body.
	body, _ := config["body"].(string)

	// Build request.
	req, err := http.NewRequestWithContext(ctx, method, rawURL, strings.NewReader(body))
	if err != nil {
		return ports.CheckResult{
			Status:  domain.StatusDown,
			Message: fmt.Sprintf("failed to create request: %s", err.Error()),
		}, nil
	}

	// Set custom headers.
	if headers, ok := config["headers"].(map[string]any); ok {
		for k, v := range headers {
			if vs, ok := v.(string); ok {
				req.Header.Set(k, vs)
			}
		}
	}

	// Execute request. Follow redirects by default (e.g. google.com → www.google.com).
	// Set follow_redirects=false in config to inspect the first response only.
	// Routed through the monitor's configured proxy, if any.
	start := time.Now()
	client, err := buildHTTPClient(ctx, config)
	if err != nil {
		return ports.CheckResult{
			Status:  domain.StatusDown,
			Message: fmt.Sprintf("proxy configuration error: %s", err.Error()),
			Failure: domain.CheckFailure{Class: domain.FailureProxy},
		}, nil
	}
	defer client.CloseIdleConnections()
	// Response content is echoed into heartbeat messages only for admin-owned
	// monitors: those messages are visible to everyone who can view the
	// monitor, so for a restricted owner they would turn a check into a read
	// primitive against whatever it can reach, including OUTBOUND_ALLOWED_CIDRS
	// ranges (#88).
	//
	//   - revealValues (JSON assertion values, OAuth2 error bodies, the host a
	//     redirect points to) needs the hub's explicit admin-owner decision; a
	//     remote probe cannot see the owner, so it does not reveal them.
	//   - revealBody (save_body_on_*) also holds on a probe: the API accepts
	//     save_body_* only on admin-owned monitors.
	revealValues := revealsResponseValues(ctx)
	revealBody := netguard.ForContext(ctx).Trusted()

	// Auth is applied after headers so method-based Authorization wins over a
	// stale Authorization header the operator left in the free-form headers field.
	if err := applyHTTPAuth(ctx, client, req, config); err != nil {
		return ports.CheckResult{
			Status:  domain.StatusDown,
			Message: fmt.Sprintf("auth configuration error: %s", err.Error()),
			Failure: domain.CheckFailure{Class: domain.FailureAuth},
		}, nil
	}

	redirects := traceRedirects(client, req.URL)
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()

	if err != nil {
		return ports.CheckResult{
			Status:    domain.StatusDown,
			LatencyMs: latencyMs,
			Message:   redirects.requestError(err, revealValues),
			Failure:   redirects.requestFailure(err),
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()

	// Read body (limit to 10 MB to prevent OOM).
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return ports.CheckResult{
			Status:    domain.StatusDown,
			LatencyMs: latencyMs,
			Message:   fmt.Sprintf("failed to read response body: %s", err.Error()),
			Failure:   redirects.requestFailure(err),
		}, nil
	}
	bodyStr := string(bodyBytes)

	// Extract TLS certificate info for HTTPS responses.
	// tls_not_after is the exact certificate NotAfter (RFC3339) — callers must
	// not reconstruct expiry by adding rounded days to "now" (Sprint C F2.1).
	var metadata map[string]string
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		cert := resp.TLS.PeerCertificates[0]
		daysRemaining := int(math.Ceil(time.Until(cert.NotAfter).Hours() / 24))
		if daysRemaining < 0 {
			daysRemaining = 0
		}
		metadata = map[string]string{
			"tls_days_remaining": strconv.Itoa(daysRemaining),
			"tls_issuer":         cert.Issuer.String(),
			"tls_not_after":      cert.NotAfter.UTC().Format(time.RFC3339),
		}
	}

	finish := func(status domain.Status, message string, class domain.FailureClass) ports.CheckResult {
		message = redirects.annotate(message, revealValues)
		result := ports.CheckResult{
			Status:    status,
			LatencyMs: latencyMs,
			Message:   message,
			Metadata:  metadata,
			RateLimit: httpRateLimit(status, resp, time.Now()),
		}
		if class != "" {
			result.Failure = domain.CheckFailure{Class: class, CrossHost: redirects.crossHost()}
			if class == domain.FailureHTTPStatus {
				result.Failure.HTTPStatus = resp.StatusCode
			}
		}
		if revealBody {
			attachSavedResponseBody(config, status, bodyStr, &result)
		}
		return result
	}

	// Validate status code against accepted rules.
	if acceptedCodes, ok := config["accepted_statuscodes"].([]any); ok && len(acceptedCodes) > 0 {
		if !isStatusCodeAccepted(resp.StatusCode, acceptedCodes) {
			return finish(domain.StatusDown, fmt.Sprintf("unexpected status code: %d", resp.StatusCode), domain.FailureHTTPStatus), nil
		}
	} else {
		// Default: accept any 2xx.
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return finish(domain.StatusDown, fmt.Sprintf("unexpected status code: %d", resp.StatusCode), domain.FailureHTTPStatus), nil
		}
	}

	// A block or challenge page often answers 200 from another host, so an
	// operator can treat leaving the monitored host as a failure.
	if strict, _ := config["treat_cross_host_redirect_as_down"].(bool); strict && redirects.crossHost() {
		return finish(domain.StatusDown, "cross-host redirect not allowed", domain.FailureRedirect), nil
	}

	// Check keyword presence in body.
	if keyword, ok := config["keyword"].(string); ok && keyword != "" {
		if !strings.Contains(bodyStr, keyword) {
			return finish(domain.StatusDown, fmt.Sprintf("keyword %q not found in response body", keyword), domain.FailureKeyword), nil
		}
	}

	// Check keyword regex against body. The pattern is tested against each
	// line individually (like grep -E), so Prometheus /metrics endpoints can
	// be validated per-metric-line.
	if pattern, ok := config["keyword_regex"].(string); ok && pattern != "" {
		rx, err := regexp.Compile(pattern)
		if err != nil {
			return finish(domain.StatusDown, fmt.Sprintf("invalid keyword_regex: %v", err), domain.FailureKeyword), nil
		}
		matched := false
		for _, line := range strings.Split(bodyStr, "\n") {
			if rx.MatchString(line) {
				matched = true
				break
			}
		}
		if !matched {
			return finish(domain.StatusDown, fmt.Sprintf("keyword_regex %q matched no line in response body", pattern), domain.FailureKeyword), nil
		}
	}

	// Check the optional JSON response assertion. A missing json_operator keeps
	// path-only monitors backward compatible; imported expected_value configs
	// implicitly use equality.
	if jsonQuery, ok := config["json_query"].(string); ok && jsonQuery != "" {
		if message := evaluateJSONAssertion(bodyStr, jsonQuery, config, revealValues); message != "" {
			return finish(domain.StatusDown, message, domain.FailureJSONAssertion), nil
		}
	}

	return finish(domain.StatusUp, fmt.Sprintf("%d - OK", resp.StatusCode), ""), nil
}

// evaluateJSONAssertion returns an empty message when the assertion passes and
// an actionable heartbeat message when it fails. revealActual adds the
// (truncated) response value to the message; Check sets it only for
// admin-owned monitors.
func evaluateJSONAssertion(body, jsonQuery string, config map[string]any, revealActual bool) string {
	if err := validateJSONAssertion(config); err != nil {
		return fmt.Sprintf("invalid JSON assertion: %s", err)
	}
	path, err := jsonAssertionPath(config, jsonQuery)
	if err != nil {
		return fmt.Sprintf("invalid JSON assertion: %s", err)
	}
	result := gjson.Get(body, path)
	operator := jsonAssertionOperator(config)

	if operator == jsonOperatorNotExists {
		if result.Exists() {
			return fmt.Sprintf("JSON path %q exists but should not", jsonQuery)
		}
		return ""
	}
	if !result.Exists() {
		return fmt.Sprintf("JSON path %q was not found in the response body", jsonQuery)
	}
	if operator == jsonOperatorExists {
		return ""
	}
	if operator == jsonOperatorHasValue {
		if jsonAssertionHasValue(result) {
			return ""
		}
		return fmt.Sprintf("JSON path %q returned an empty value", jsonQuery)
	}

	// For restricted owners, failure messages name the query and the
	// operator's expected value but never the response value (see revealValues
	// in Check).
	expected, _ := config["expected_value"].(string)
	actual := jsonAssertionValue(result)
	got := ""
	if revealActual {
		got = fmt.Sprintf(" (got %q)", compactJSONAssertionValue(actual))
	}
	switch operator {
	case jsonOperatorEquals:
		if actual != expected {
			return fmt.Sprintf("JSON path %q did not equal %q%s", jsonQuery, expected, got)
		}
	case jsonOperatorNotEquals:
		if actual == expected {
			return fmt.Sprintf("JSON path %q returned the disallowed value %q", jsonQuery, expected)
		}
	case jsonOperatorContains:
		if !strings.Contains(actual, expected) {
			return fmt.Sprintf("JSON path %q did not contain %q%s", jsonQuery, expected, got)
		}
	case jsonOperatorNotContains:
		if strings.Contains(actual, expected) {
			return fmt.Sprintf("JSON path %q returned a value containing disallowed text %q%s", jsonQuery, expected, got)
		}
	}
	return ""
}

func jsonAssertionHasValue(result gjson.Result) bool {
	switch result.Type {
	case gjson.Null:
		return false
	case gjson.String:
		return result.Str != ""
	case gjson.JSON:
		if result.IsArray() {
			return len(result.Array()) > 0
		}
		if result.IsObject() {
			return len(result.Map()) > 0
		}
		return strings.TrimSpace(result.Raw) != ""
	default:
		// false and 0 are concrete JSON values, not empty values.
		return true
	}
}

// revealsResponseValues reports whether response values may be echoed into a
// check message: only when the hub attached an admin owner's trust.
func revealsResponseValues(ctx context.Context) bool {
	return domain.OutboundTrustFrom(ctx) == domain.OutboundTrustAdmin
}

// compactJSONAssertionValue truncates a response value for a heartbeat
// message.
func compactJSONAssertionValue(value string) string {
	const maxRunes = 160
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes]) + "…"
}

func jsonAssertionValue(result gjson.Result) string {
	if result.Type == gjson.Null && result.Raw == "null" {
		return "null"
	}
	return result.String()
}

// applyHTTPAuth mutates req with the configured auth method.
// Supported methods: none (default), basic, bearer, oauth2_cc (client credentials).
// NTLM and mTLS are intentionally unsupported.
func applyHTTPAuth(ctx context.Context, client *http.Client, req *http.Request, config map[string]any) error {
	method, _ := config["auth_method"].(string)
	method = strings.ToLower(strings.TrimSpace(method))
	switch method {
	case "", "none":
		return nil
	case "basic":
		user, _ := config["auth_username"].(string)
		pass, _ := config["auth_password"].(string)
		if user == "" {
			return fmt.Errorf("auth_username is required for basic auth")
		}
		req.SetBasicAuth(user, pass)
		return nil
	case "bearer":
		token, _ := config["auth_bearer_token"].(string)
		if token == "" {
			// Also accept the shorter key some importers/UIs may use.
			token, _ = config["auth_token"].(string)
		}
		if token == "" {
			return fmt.Errorf("auth_bearer_token is required for bearer auth")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	case "oauth2_cc", "oauth2", "oauth2_client_credentials":
		token, err := fetchOAuth2ClientCredentialsToken(ctx, client, config)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	default:
		return fmt.Errorf("unsupported auth_method %q (supported: none, basic, bearer, oauth2_cc)", method)
	}
}

// fetchOAuth2ClientCredentialsToken exchanges client_id/client_secret for an
// access_token at oauth2_token_url (RFC 6749 §4.4). Scopes are optional.
func fetchOAuth2ClientCredentialsToken(ctx context.Context, client *http.Client, config map[string]any) (string, error) {
	tokenURL, _ := config["oauth2_token_url"].(string)
	clientID, _ := config["oauth2_client_id"].(string)
	clientSecret, _ := config["oauth2_client_secret"].(string)
	scopes, _ := config["oauth2_scopes"].(string)
	if tokenURL == "" {
		return "", fmt.Errorf("oauth2_token_url is required for oauth2_cc")
	}
	if clientID == "" || clientSecret == "" {
		return "", fmt.Errorf("oauth2_client_id and oauth2_client_secret are required for oauth2_cc")
	}

	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	if strings.TrimSpace(scopes) != "" {
		form.Set("scope", strings.TrimSpace(scopes))
	}

	tokenReq, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build oauth2 token request: %w", err)
	}
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenReq.SetBasicAuth(clientID, clientSecret)

	if client == nil {
		client = netguard.ForContext(ctx).Client(30 * time.Second)
	}
	resp, err := client.Do(tokenReq)
	if err != nil {
		return "", fmt.Errorf("oauth2 token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read oauth2 token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The response body is echoed only for admin-owned monitors (see
		// revealValues in Check).
		if !revealsResponseValues(ctx) {
			return "", fmt.Errorf("oauth2 token endpoint returned %d", resp.StatusCode)
		}
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 200 {
			snippet = snippet[:200] + "…"
		}
		return "", fmt.Errorf("oauth2 token endpoint returned %d: %s", resp.StatusCode, snippet)
	}

	accessToken := gjson.GetBytes(raw, "access_token").String()
	if accessToken == "" {
		return "", fmt.Errorf("oauth2 token response missing access_token")
	}
	return accessToken, nil
}

// attachSavedResponseBody appends a truncated response body to Message (and
// Metadata["response_body"]) when the operator opted in via save_body_on_error
// or save_body_on_success. Check calls it only for admin-owned monitors, and
// the API refuses save_body_* on a monitor whose owner is not an admin. The
// truncated Message is what notifications surface
// via AlertContext.CheckOutput (wired from heartbeat Msg).
func attachSavedResponseBody(config map[string]any, status domain.Status, body string, result *ports.CheckResult) {
	if result == nil || body == "" {
		return
	}
	saveErr, _ := config["save_body_on_error"].(bool)
	saveOK, _ := config["save_body_on_success"].(bool)
	want := (status == domain.StatusDown && saveErr) || (status == domain.StatusUp && saveOK)
	if !want {
		return
	}

	truncated := body
	if len(truncated) > maxSavedResponseBody {
		truncated = truncated[:maxSavedResponseBody] + "…(truncated)"
	}
	if result.Metadata == nil {
		result.Metadata = map[string]string{}
	}
	result.Metadata["response_body"] = truncated
	result.Message = result.Message + "\n\nResponse body:\n" + truncated
}

// isStatusCodeAccepted returns true if the status code matches any of the acceptance rules.
// Each rule can be a range like "200-299" or an exact code like "301".
func isStatusCodeAccepted(code int, rules []any) bool {
	for _, rule := range rules {
		ruleStr, ok := rule.(string)
		if !ok {
			continue
		}
		if idx := strings.Index(ruleStr, "-"); idx != -1 {
			low, err1 := strconv.Atoi(ruleStr[:idx])
			high, err2 := strconv.Atoi(ruleStr[idx+1:])
			if err1 == nil && err2 == nil && code >= low && code <= high {
				return true
			}
		} else {
			if val, err := strconv.Atoi(ruleStr); err == nil && code == val {
				return true
			}
		}
	}
	return false
}

// operatorTLSIgnoreConfig builds a TLS client config for monitors that opt into
// skipping certificate verification (self-signed / broken lab hosts).
// MinVersion still enforces TLS 1.2+; only peer certificate trust is relaxed.
//
// This is never the global default — only monitors with tls_ignore / TLSIgnore
// set by an operator use this config (uptime checks against broken lab certs).
func operatorTLSIgnoreConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// codeql[go/disabled-certificate-check]: per-monitor operator opt-in (Monitor.TLSIgnore), not a global bypass
		InsecureSkipVerify: true,
	}
}
