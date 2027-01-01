package services

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// RepairBackupDocument changes values that could not be saved through the forms
// to the closest ones that can be used, and names each change. One old value
// must not cost a whole monitor, channel or window, and a region refuses its
// complete configuration when one value is out of range. Values that have no
// usable neighbor are left alone; Import refuses those items one by one.
func RepairBackupDocument(doc *BackupDocument) []ImportSkipped {
	var notes []ImportSkipped
	changed := func(kind string, id int64, name, reason string) {
		notes = append(notes, ImportSkipped{Kind: kind, ID: id, Name: name, Reason: reason})
	}
	for i := range doc.Proxies {
		p := &doc.Proxies[i]
		if host, ok := bareProxyHost(p.Host); ok {
			p.Host = host
			changed("proxy", p.ID, host, "the host is stored without its scheme, port and path")
		}
	}
	for i := range doc.Notifications {
		n := &doc.Notifications[i]
		if name := usableConfigName(n.Name, "Channel", n.ID, false); name != n.Name {
			n.Name = name
			changed("notification", n.ID, name, changedFields("name"))
		}
	}
	for i := range doc.MonitorGroups {
		g := &doc.MonitorGroups[i]
		if name := usableConfigName(g.Name, "Group", g.ID, false); name != g.Name {
			g.Name = name
			changed("monitor_group", g.ID, name, changedFields("name"))
		}
	}
	for i := range doc.Monitors {
		if fields := repairBackupMonitor(&doc.Monitors[i]); len(fields) > 0 {
			changed("monitor", doc.Monitors[i].ID, doc.Monitors[i].Name, changedFields(fields...))
		}
	}
	for i := range doc.MaintenanceWindows {
		mw := &doc.MaintenanceWindows[i]
		// Such a window has been evaluated in UTC since time zones exist.
		if _, err := time.LoadLocation(mw.Timezone); err != nil || mw.Timezone == "Local" {
			changed("maintenance", mw.ID, mw.Title, fmt.Sprintf("time zone %q is not known; the window now uses UTC", mw.Timezone))
			mw.Timezone = "UTC"
		}
	}
	return notes
}

func changedFields(fields ...string) string {
	return "changed to the closest value that can be used: " + strings.Join(fields, ", ")
}

// repairBackupMonitor applies the limits a region's configuration has and
// returns the names of the changed fields. An interval or timeout of zero means
// "not set" in a document and gets its default on import, without a note.
func repairBackupMonitor(bm *BackupMonitor) []string {
	before := domain.Monitor{
		ID: bm.ID, Name: bm.Name, Description: bm.Description, Owner: bm.Owner,
		Interval: max(bm.Interval, 1), Timeout: bm.Timeout,
		RetryInterval: bm.RetryInterval, MaxRetries: bm.MaxRetries, ResendInterval: bm.ResendInterval,
		AcceptedStatusCodes: bm.AcceptedStatusCodes,
	}
	if before.Timeout <= 0 {
		before.Timeout = 1
	}
	after := usableConfigMonitor(&before, false)
	var fields []string
	note := func(different bool, field string) bool {
		if different {
			fields = append(fields, field)
		}
		return different
	}
	if note(after.Name != before.Name, "name") {
		bm.Name = after.Name
	}
	if note(after.Description != before.Description, "description") {
		bm.Description = after.Description
	}
	if note(after.Owner != before.Owner, "owner") {
		bm.Owner = after.Owner
	}
	if note(after.Interval != before.Interval, "interval") {
		bm.Interval = after.Interval
	}
	if note(after.Timeout != before.Timeout, "timeout") {
		bm.Timeout = after.Timeout
	}
	if note(after.RetryInterval != before.RetryInterval, "retry_interval") {
		bm.RetryInterval = after.RetryInterval
	}
	if note(after.MaxRetries != before.MaxRetries, "max_retries") {
		bm.MaxRetries = after.MaxRetries
	}
	if note(after.ResendInterval != before.ResendInterval, "resend_interval") {
		bm.ResendInterval = after.ResendInterval
	}
	if note(!slices.Equal(after.AcceptedStatusCodes, before.AcceptedStatusCodes), "accepted_statuscodes") {
		bm.AcceptedStatusCodes = after.AcceptedStatusCodes
	}
	return fields
}

// bareProxyHost takes the name or address out of a host that was saved as a URL.
// It reports false when the host is usable as it is or holds no usable name.
func bareProxyHost(host string) (string, bool) {
	if domain.ValidProxyHost(host) {
		return "", false
	}
	raw := strings.TrimSpace(host)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	// Credentials in the host belong to the user name and password fields; they
	// are not dropped silently.
	if err != nil || parsed.User != nil || !domain.ValidProxyHost(parsed.Hostname()) {
		return "", false
	}
	return parsed.Hostname(), true
}

// monitorSettingErrors lists the values that could not be carried in the
// configuration a region runs on.
func monitorSettingErrors(m *domain.Monitor) []error {
	checks := []error{
		domain.ValidateConfigName(m.Name),
		domain.ValidateConfigText("description", m.Description),
		domain.ValidateConfigText("owner", m.Owner),
		domain.ValidateConfigCount("retry_interval", m.RetryInterval, domain.MaxConfigCount),
		domain.ValidateConfigCount("max_retries", m.MaxRetries, domain.MaxConfigCount),
		domain.ValidateConfigCount("resend_interval", m.ResendInterval, domain.MaxConfigMinutes),
		domain.ValidateConfigSettings(m.Config),
	}
	if m.Interval > domain.MaxConfigCount || m.Timeout > domain.MaxConfigCount {
		checks = append(checks, fmt.Errorf("%w: interval and timeout must be at most %d", domain.ErrValidation, domain.MaxConfigCount))
	}
	if len(m.AcceptedStatusCodes) > domain.MaxAcceptedStatusCodes {
		checks = append(checks, fmt.Errorf("%w: accepted_statuscodes must have at most %d entries; use ranges", domain.ErrValidation, domain.MaxAcceptedStatusCodes))
	}
	return slices.DeleteFunc(checks, func(err error) bool { return err == nil })
}

// validationMessage returns what is wrong without the prefixes of the error.
func validationMessage(err error) string {
	if _, message, ok := strings.Cut(err.Error(), domain.ErrValidation.Error()+": "); ok {
		return message
	}
	return err.Error()
}
