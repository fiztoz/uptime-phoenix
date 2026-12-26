package domain

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// LocalCheckSettings is what one applied revision says about a monitor that the hub
// checks itself.
type LocalCheckSettings struct {
	Revision   int64
	Generation int64
	// Digest is the CheckDigest of the monitor.
	Digest [sha256.Size]byte
	// Monitor has the settings that the digest leaves out: what to do with a result.
	Monitor Monitor
	// NotificationIDs are the linked channels that are turned on.
	NotificationIDs []int64
	// Escalation is the first step of the monitor's policy. It is nil if there is no
	// policy, the policy is turned off or it has no steps.
	Escalation *EscalationStep
}

// CheckDigest covers everything that a check result depends on: what is checked, how,
// and what counts as up. A result stays valid under newer settings while the digest is
// the same. When to check and what to do with a result do not count. A setting that is
// added to Monitor counts until it is cleared here.
func CheckDigest(monitor *Monitor, proxy *Proxy) ([sha256.Size]byte, error) {
	if monitor == nil {
		return [sha256.Size]byte{}, ErrValidation
	}
	check := struct {
		Monitor Monitor
		Proxy   *Proxy
	}{*monitor, proxy}
	m := &check.Monitor
	m.Name, m.Description, m.Owner, m.CertExpiryNotify = "", "", "", false
	m.RetryInterval, m.MaxRetries, m.ResendInterval = 0, 0, 0
	if m.Type != "push" { // A push monitor is down after an interval without a push.
		m.Interval = 0
	}
	settings, err := json.Marshal(check)
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("encode check settings: %w", ErrValidation)
	}
	defer clear(settings)
	return sha256.Sum256(settings), nil
}
