package domain

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Limits every stored setting must keep so that one value can never make the
// configuration a region runs on unusable. Forms and APIs check them on save;
// resolving a region's configuration repairs what was stored before.
const (
	// MaxConfigNameLength counts characters, as the database column does.
	MaxConfigNameLength = 255
	// MaxConfigTextBytes bounds descriptions and owners.
	MaxConfigTextBytes = 16 << 10
	// MaxConfigSettingsBytes bounds the encoded settings of a monitor or channel.
	MaxConfigSettingsBytes = 64 << 10
	// MaxAcceptedStatusCodes bounds the accepted codes and ranges of a monitor.
	MaxAcceptedStatusCodes = 64
	// MaxConfigCount bounds intervals and counters to the database column.
	MaxConfigCount = math.MaxInt32
	// MaxConfigMinutes is the longest minute count that still fits a duration.
	MaxConfigMinutes = 153_722_867
)

// ConfigItemError names the setting that keeps a region's configuration from
// being applied. It carries an ID only, never a name, address or credential, so
// it is safe to log.
type ConfigItemError struct {
	Kind string
	ID   int64
	Err  error
}

func (e *ConfigItemError) Error() string { return fmt.Sprintf("%s %d: %v", e.Kind, e.ID, e.Err) }

// Unwrap keeps errors.Is working on the reason.
func (e *ConfigItemError) Unwrap() error { return e.Err }

// ValidateConfigName checks the name of a monitor or notification channel.
func ValidateConfigName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: name is required", ErrValidation)
	}
	if utf8.RuneCountInString(name) > MaxConfigNameLength {
		return fmt.Errorf("%w: name must be at most %d characters", ErrValidation, MaxConfigNameLength)
	}
	return nil
}

// ValidateConfigText checks a description or owner; field names it in the error.
func ValidateConfigText(field, text string) error {
	if len(text) > MaxConfigTextBytes {
		return fmt.Errorf("%w: %s must be at most %d KiB", ErrValidation, field, MaxConfigTextBytes>>10)
	}
	return nil
}

// ValidateConfigSettings checks the size of monitor or channel settings.
func ValidateConfigSettings(settings map[string]any) error {
	data, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("%w: config cannot be stored", ErrValidation)
	}
	if len(data) > MaxConfigSettingsBytes {
		return fmt.Errorf("%w: config must be at most %d KiB", ErrValidation, MaxConfigSettingsBytes>>10)
	}
	return nil
}

// ValidateConfigCount checks a retry, interval or resend value; field names it
// in the error.
func ValidateConfigCount(field string, value, maximum int) error {
	if value < 0 || value > maximum {
		return fmt.Errorf("%w: %s must be between 0 and %d", ErrValidation, field, maximum)
	}
	return nil
}

// ValidProxyHost reports whether host is a bare name or address: no scheme,
// credentials, path or port.
func ValidProxyHost(host string) bool {
	if strings.TrimSpace(host) == "" || len(host) > 4096 || strings.ContainsAny(host, " \t\r\n/@?#[]") {
		return false
	}
	// net.JoinHostPort also supports unbracketed IPv6 literals, which is how the
	// HTTP checker builds the proxy address.
	if strings.Contains(host, ":") {
		if _, err := netip.ParseAddr(host); err != nil {
			return false
		}
	}
	address := url.URL{Scheme: "http", Host: net.JoinHostPort(host, "80")}
	parsed, err := url.Parse(address.String())
	return err == nil && parsed.Hostname() == host && parsed.Port() == "80"
}
