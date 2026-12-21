package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNormalizeAutomationHTTPCreateDefaults(t *testing.T) {
	c, canonical, err := NormalizeAutomationHTTPCreate(map[string]any{"name": " Checkout ", "url": "HTTPS://Shop.Example.com/health"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Checkout" || c.URL != "https://shop.example.com/health" || c.Method != "GET" ||
		c.Interval != 60 || c.Timeout != 30 || c.MaxRetries != 0 || len(c.AcceptedStatusCodes) != 1 ||
		c.AcceptedStatusCodes[0] != "200-299" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	want := `{"accepted_status_codes":["200-299"],"description":"","interval":60,"max_retries":0,"method":"GET","name":"Checkout","retry_interval":0,"timeout":30,"url":"https://shop.example.com/health"}`
	if canonical != want {
		t.Fatalf("canonical = %s", canonical)
	}
	decoded, err := DecodeAutomationHTTPCreate(canonical)
	if err != nil || decoded.URL != c.URL || decoded.Timeout != c.Timeout {
		t.Fatalf("canonical command did not decode: %v", err)
	}
	short, _, err := NormalizeAutomationHTTPCreate(map[string]any{"name": "a", "url": "http://a.example", "interval": float64(10)})
	if err != nil || short.Timeout != 8 {
		t.Fatalf("short-interval timeout default = %v, %v", short.Timeout, err)
	}
	m := c.Monitor(7, 3, time.Unix(1_800_000_000, 0))
	if m.Active || m.Type != "http" || m.UserID != 7 || m.GroupID == nil || *m.GroupID != 3 ||
		m.Config["url"] != c.URL || m.Config["method"] != "GET" || len(m.Config) != 2 || m.Weight != 2000 {
		t.Fatalf("unexpected monitor: %+v", m)
	}
}

func TestNormalizeAutomationHTTPCreateRefusals(t *testing.T) {
	base := func() map[string]any { return map[string]any{"name": "n", "url": "https://example.com/"} }
	cases := map[string]func(map[string]any){
		"unknown field":     func(r map[string]any) { r["headers"] = map[string]any{"Authorization": "x"} },
		"proxy":             func(r map[string]any) { r["proxy_id"] = float64(1) },
		"active":            func(r map[string]any) { r["active"] = true },
		"no name":           func(r map[string]any) { delete(r, "name") },
		"long name":         func(r map[string]any) { r["name"] = strings.Repeat("n", 151) },
		"control character": func(r map[string]any) { r["name"] = "a\nb" },
		"no url":            func(r map[string]any) { delete(r, "url") },
		"ftp":               func(r map[string]any) { r["url"] = "ftp://example.com" },
		"no scheme":         func(r map[string]any) { r["url"] = "example.com/health" },
		"user info":         func(r map[string]any) { r["url"] = "https://user:pass@example.com/" },
		"query":             func(r map[string]any) { r["url"] = "https://example.com/?token=abc" },
		"empty query":       func(r map[string]any) { r["url"] = "https://example.com/?" },
		"fragment":          func(r map[string]any) { r["url"] = "https://example.com/#x" },
		"post":              func(r map[string]any) { r["method"] = "POST" },
		"string interval":   func(r map[string]any) { r["interval"] = "60" },
		"fraction interval": func(r map[string]any) { r["interval"] = 1.5 },
		"zero interval":     func(r map[string]any) { r["interval"] = float64(0) },
		"slow timeout":      func(r map[string]any) { r["interval"] = float64(20); r["timeout"] = float64(20) },
		"too many retries":  func(r map[string]any) { r["max_retries"] = float64(11) },
		"bad status code":   func(r map[string]any) { r["accepted_status_codes"] = []any{"2xx"} },
		"reversed range":    func(r map[string]any) { r["accepted_status_codes"] = []any{"299-200"} },
	}
	for name, mutate := range cases {
		raw := base()
		mutate(raw)
		if _, _, err := NormalizeAutomationHTTPCreate(raw); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: expected validation error, got %v", name, err)
		}
	}
	if _, err := DecodeAutomationHTTPCreate(`{"name":"n","url":"https://example.com/"}`); !errors.Is(err, ErrValidation) {
		t.Error("a non-canonical stored command decoded")
	}
}
