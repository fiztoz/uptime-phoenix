package domain

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// AutomationHTTPCreate is the only command a plan can apply in this release
// (L01): one paused, local HTTP monitor with an explicit allowlist of safe
// fields. Anything else (headers, body, auth, proxy, keywords, saved bodies,
// probe placement, TLS options) is refused rather than ignored, and secrets
// can only be added later in the normal protected UI.
type AutomationHTTPCreate struct {
	Name                string
	Description         string
	URL                 string
	Method              string
	Interval            int
	Timeout             float64
	MaxRetries          int
	RetryInterval       int
	AcceptedStatusCodes []string
}

// Limits for the automation create command.
const (
	automationNameMax        = 150
	automationDescriptionMax = 1000
	automationURLMax         = 2048
	automationMaxRetries     = 10
	automationMaxInterval    = 24 * 60 * 60
)

// automationCreateFields is the explicit allowlist of command keys.
var automationCreateFields = map[string]bool{
	"name": true, "description": true, "url": true, "method": true, "interval": true,
	"timeout": true, "max_retries": true, "retry_interval": true, "accepted_status_codes": true,
}

func automationInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrValidation, fmt.Sprintf(format, args...))
}

// NormalizeAutomationHTTPCreate validates a requested create, fills the same
// defaults as the native create form and returns the command with its
// canonical JSON. Unknown keys are an error.
func NormalizeAutomationHTTPCreate(raw map[string]any) (AutomationHTTPCreate, string, error) {
	for key := range raw {
		if !automationCreateFields[key] {
			return AutomationHTTPCreate{}, "", automationInvalid("field %q is not allowed", key)
		}
	}
	var c AutomationHTTPCreate
	var err error
	if c.Name, err = automationString(raw, "name", automationNameMax); err != nil {
		return c, "", err
	}
	if c.Name == "" {
		return c, "", automationInvalid("name is required")
	}
	if c.Description, err = automationString(raw, "description", automationDescriptionMax); err != nil {
		return c, "", err
	}
	rawURL, err := automationString(raw, "url", automationURLMax)
	if err != nil {
		return c, "", err
	}
	if c.URL, err = normalizeAutomationURL(rawURL); err != nil {
		return c, "", err
	}
	method, err := automationString(raw, "method", 8)
	if err != nil {
		return c, "", err
	}
	switch strings.ToUpper(method) {
	case "", "GET":
		c.Method = "GET"
	case "HEAD":
		c.Method = "HEAD"
	default:
		return c, "", automationInvalid("method must be GET or HEAD")
	}
	if c.Interval, err = automationInt(raw, "interval", 60); err != nil {
		return c, "", err
	}
	if c.Interval <= 0 || c.Interval > automationMaxInterval {
		return c, "", automationInvalid("interval must be between 1 and %d seconds", automationMaxInterval)
	}
	c.Timeout = min(30, float64(c.Interval)*0.8)
	if v, ok := raw["timeout"]; ok {
		f, ok := v.(float64)
		if !ok || f <= 0 {
			return c, "", automationInvalid("timeout must be a positive number of seconds")
		}
		c.Timeout = f
	}
	// The same timing rule as every other monitor create, not a copy of it.
	if err := ValidateMonitorTiming(c.Interval, c.Timeout); err != nil {
		return c, "", automationInvalid("%s", err)
	}
	if c.MaxRetries, err = automationInt(raw, "max_retries", 0); err != nil {
		return c, "", err
	}
	if c.MaxRetries < 0 || c.MaxRetries > automationMaxRetries {
		return c, "", automationInvalid("max_retries must be between 0 and %d", automationMaxRetries)
	}
	if c.RetryInterval, err = automationInt(raw, "retry_interval", 0); err != nil {
		return c, "", err
	}
	if c.RetryInterval < 0 || c.RetryInterval > automationMaxInterval {
		return c, "", automationInvalid("retry_interval is out of range")
	}
	if c.AcceptedStatusCodes, err = automationStatusCodes(raw["accepted_status_codes"]); err != nil {
		return c, "", err
	}
	// Plans keep their stricter canonical form (three-digit codes, at most
	// ten), and must also pass the shared rule every monitor create uses.
	if err := ValidateAcceptedStatusCodes(c.AcceptedStatusCodes); err != nil {
		return c, "", automationInvalid("%s", err)
	}
	return c, c.canonical(), nil
}

// DecodeAutomationHTTPCreate reads a stored canonical command and refuses one
// that is not exactly what NormalizeAutomationHTTPCreate would write.
func DecodeAutomationHTTPCreate(command string) (AutomationHTTPCreate, error) {
	var raw map[string]any
	if err := json.Unmarshal([]byte(command), &raw); err != nil {
		return AutomationHTTPCreate{}, automationInvalid("stored command is not JSON")
	}
	c, canonical, err := NormalizeAutomationHTTPCreate(raw)
	if err != nil {
		return AutomationHTTPCreate{}, err
	}
	if canonical != command {
		return AutomationHTTPCreate{}, automationInvalid("stored command is not canonical")
	}
	return c, nil
}

// canonical encodes every field with its default filled in. Map keys are
// sorted by encoding/json, so equal commands encode identically.
func (c AutomationHTTPCreate) canonical() string {
	codes := make([]any, len(c.AcceptedStatusCodes))
	for i, code := range c.AcceptedStatusCodes {
		codes[i] = code
	}
	out, _ := json.Marshal(map[string]any{
		"name": c.Name, "description": c.Description, "url": c.URL, "method": c.Method,
		"interval": c.Interval, "timeout": c.Timeout, "max_retries": c.MaxRetries,
		"retry_interval": c.RetryInterval, "accepted_status_codes": codes,
	})
	return string(out)
}

// Monitor builds the paused monitor the command creates for owner in group.
// It is never active: activation is a separate, later decision.
func (c AutomationHTTPCreate) Monitor(ownerID, groupID int64, now time.Time) *Monitor {
	group := groupID
	return &Monitor{
		UserID: ownerID, Name: c.Name, Description: c.Description, Type: "http", Active: false,
		Interval: c.Interval, RetryInterval: c.RetryInterval, MaxRetries: c.MaxRetries, Timeout: c.Timeout,
		Config:              map[string]any{"url": c.URL, "method": c.Method},
		AcceptedStatusCodes: append([]string(nil), c.AcceptedStatusCodes...),
		GroupID:             &group, Weight: 2000, CreatedAt: now, UpdatedAt: now,
	}
}

func automationString(raw map[string]any, key string, limit int) (string, error) {
	v, ok := raw[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", automationInvalid("%s must be a string", key)
	}
	s = strings.TrimSpace(s)
	if len(s) > limit {
		return "", automationInvalid("%s is longer than %d characters", key, limit)
	}
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			return "", automationInvalid("%s contains a control character", key)
		}
	}
	return s, nil
}

func automationInt(raw map[string]any, key string, def int) (int, error) {
	v, ok := raw[key]
	if !ok || v == nil {
		return def, nil
	}
	f, ok := v.(float64)
	if !ok || f != float64(int(f)) {
		return 0, automationInvalid("%s must be a whole number", key)
	}
	return int(f), nil
}

// normalizeAutomationURL accepts an absolute http or https URL with a host
// and refuses anything that can carry a secret: user info, a query string or
// a fragment. Those can be added later through the protected native form.
// The maintainer kept this rule on 2026-12-21: no token in a URL may reach a
// plan, its digest or the audit record.
func normalizeAutomationURL(raw string) (string, error) {
	if raw == "" {
		return "", automationInvalid("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", automationInvalid("url is not valid")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", automationInvalid("url must start with http:// or https://")
	case u.Host == "" || u.Hostname() == "":
		return "", automationInvalid("url must have a host")
	case u.User != nil:
		return "", automationInvalid("url must not contain a user name or password")
	case u.RawQuery != "" || u.ForceQuery:
		return "", automationInvalid("url must not contain a query string")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "", automationInvalid("url must not contain a fragment")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String(), nil
}

func automationStatusCodes(v any) ([]string, error) {
	if v == nil {
		return []string{"200-299"}, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, automationInvalid("accepted_status_codes must be a list")
	}
	if len(list) == 0 {
		return []string{"200-299"}, nil
	}
	if len(list) > 10 {
		return nil, automationInvalid("accepted_status_codes allows at most 10 entries")
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, ok := item.(string)
		if !ok || !validStatusCodeRange(strings.TrimSpace(s)) {
			return nil, automationInvalid("accepted status codes look like 200 or 200-299")
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out, nil
}

func validStatusCodeRange(s string) bool {
	lo, hi, isRange := strings.Cut(s, "-")
	a, err := strconv.Atoi(lo)
	if err != nil || len(lo) != 3 || a < 100 || a > 599 {
		return false
	}
	if !isRange {
		return true
	}
	b, err := strconv.Atoi(hi)
	return err == nil && len(hi) == 3 && b >= a && b <= 599
}

// AutomationReceipt records what an applied plan did.
type AutomationReceipt struct {
	OperationID string
	MonitorID   int64
	AppliedAt   time.Time
}

// EncodeAutomationReceipt is the stored receipt body.
func EncodeAutomationReceipt(r AutomationReceipt) string {
	out, _ := json.Marshal(map[string]any{"monitor_id": r.MonitorID})
	return string(out)
}
