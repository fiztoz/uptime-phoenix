package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestConfigLimits(t *testing.T) {
	for name, err := range map[string]error{
		"blank name":       ValidateConfigName(" \t"),
		"long name":        ValidateConfigName(strings.Repeat("ก", MaxConfigNameLength+1)),
		"long text":        ValidateConfigText("owner", strings.Repeat("a", MaxConfigTextBytes+1)),
		"negative count":   ValidateConfigCount("max_retries", -1, MaxConfigCount),
		"large count":      ValidateConfigCount("max_retries", 11, 10),
		"large settings":   ValidateConfigSettings(map[string]any{"body": strings.Repeat("a", MaxConfigSettingsBytes)}),
		"invalid settings": ValidateConfigSettings(map[string]any{"body": make(chan int)}),
	} {
		if !errors.Is(err, ErrValidation) {
			t.Errorf("%s: %v, want ErrValidation", name, err)
		}
	}
	for name, err := range map[string]error{
		"full name":      ValidateConfigName(strings.Repeat("ก", MaxConfigNameLength)),
		"full text":      ValidateConfigText("owner", strings.Repeat("a", MaxConfigTextBytes)),
		"zero count":     ValidateConfigCount("max_retries", 0, MaxConfigCount),
		"empty settings": ValidateConfigSettings(nil),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidProxyHost(t *testing.T) {
	for _, host := range []string{"proxy.test", "127.0.0.1", "::1", "fe80::1%en0"} {
		if !ValidProxyHost(host) {
			t.Errorf("%q refused", host)
		}
	}
	for _, host := range []string{"", " ", "http://proxy.test", "proxy.test:8080", "user@proxy.test", "proxy.test/path", "proxy test", "proxy.test\n", "[::1]", strings.Repeat("a", 4097)} {
		if ValidProxyHost(host) {
			t.Errorf("%q accepted", host)
		}
	}
}
