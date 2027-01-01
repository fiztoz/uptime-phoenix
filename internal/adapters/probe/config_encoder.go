package probe

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// LocalConfigEncoder emits the explicit internal local snapshot dialect. It
// exposes no user, administrative, push-token or database-only model fields.
type LocalConfigEncoder struct{}

var _ ports.LocalProbeConfigEncoder = LocalConfigEncoder{}

// EncodeLocal serializes a deterministic, bounded complete dependency closure.
// The result contains credentials and must only enter the protected store.
func (LocalConfigEncoder) EncodeLocal(d domain.LocalProbeConfigDefinition) ([]byte, error) {
	return encodeProbeConfigDefinition(d, false)
}

func encodeProbeConfigDefinition(d domain.LocalProbeConfigDefinition, remote bool) ([]byte, error) {
	if (d.Target.ProbeID == domain.LocalProbeID) == remote || !domain.ValidProbeConfigTarget(d.Target) || d.Revision <= 0 || d.CreatedAt.IsZero() || d.EffectiveAt.IsZero() ||
		len(d.Assignments) > MaxConfigAssignments || len(d.Notifications) > MaxConfigDependencies || len(d.Templates) > MaxConfigDependencies || len(d.Policies) > MaxConfigDependencies || len(d.Proxies) > MaxConfigDependencies || len(d.Maintenance) > MaxConfigDependencies {
		return nil, domain.ErrValidation
	}
	s := ConfigSnapshot{
		SchemaVersion: 1, HubID: d.Target.HubID, ProbeID: d.Target.ProbeID, Revision: Decimal(d.Revision),
		CreatedAt: configTime(d.CreatedAt), EffectiveAt: configTime(d.EffectiveAt),
		Assignments: []ConfigAssignment{}, NotificationChannels: []ConfigChannel{}, NotificationTemplates: []ConfigTemplate{},
		MaintenanceWindows: []ConfigMaintenance{}, ProxyBindings: []ConfigProxy{}, EscalationPolicies: []ConfigEscalation{},
		// The local hub has no source connection watchdog. Remote settings need
		// their own authoritative configuration before a remote builder is enabled.
		Watchdog: ConfigWatchdog{LostAfterSeconds: 90, RecoverAfterSeconds: 30, NotificationIDs: []int64{}},
	}
	if remote {
		w := d.Watchdog
		// Hand-authored legacy definitions have no settings. Resolved source
		// definitions always supply validated defaults or saved complete intent.
		if w.LostAfterSeconds == 0 && w.RecoverAfterSeconds == 0 && !w.Enabled && w.ResendInterval == 0 && len(w.NotificationIDs) == 0 {
			w = domain.DefaultProbeWatchdogSettings()
		}
		if domain.ValidateProbeWatchdogSettings(w) != nil {
			return nil, domain.ErrValidation
		}
		s.Watchdog = ConfigWatchdog{Enabled: w.Enabled, LostAfterSeconds: w.LostAfterSeconds, RecoverAfterSeconds: w.RecoverAfterSeconds, ResendInterval: w.ResendInterval, NotificationIDs: sortedConfigList(w.NotificationIDs)}
		if d.Probe.Name != "" || d.Probe.Location != "" {
			s.Probe = &ConfigProbeDisplay{Name: d.Probe.Name, Location: d.Probe.Location}
		}
	}
	for _, assignment := range d.Assignments {
		a, err := encodeLocalAssignment(assignment)
		if err != nil {
			if assignment.Monitor == nil {
				return nil, err
			}
			return nil, &domain.ConfigItemError{Kind: "monitor", ID: assignment.Monitor.ID, Err: err}
		}
		if remote && assignment.Monitor.Type == "docker" {
			if assignment.ResourceBinding == nil || !domain.ValidProbeResourceBinding(*assignment.ResourceBinding) {
				return nil, ErrUnsupportedCapability
			}
			// Preserve local monitor configuration for local execution. Remote
			// snapshots export only the container, never a hub daemon address.
			a.Monitor.Config, err = encodeConfigObject(map[string]any{"container": assignment.Monitor.Config["container"]}, MaxConfigObjectBytes)
			if err != nil {
				return nil, err
			}
			a.ResourceBindings = []ResourceBinding{ResourceBinding(*assignment.ResourceBinding)}
		} else if assignment.ResourceBinding != nil {
			return nil, domain.ErrValidation
		}
		if remote && a.ProxyBindingKey != nil {
			protocol, found := proxyProtocol(d.Proxies, assignment.Monitor.ProxyID)
			if !found {
				return nil, domain.ErrValidation
			}
			// A proxy the checker will not dial must not activate and then be ignored.
			if !checker.ProxyCapable(assignment.Monitor.Type) || !checker.SupportedProxyProtocol(protocol) {
				return nil, ErrUnsupportedCapability
			}
			name := checker.ProxyCapabilityName(protocol)
			if !containsCapability(a.RequiredCapabilities, name) {
				a.RequiredCapabilities = append(a.RequiredCapabilities, name)
				slices.Sort(a.RequiredCapabilities)
			}
		}
		s.Assignments = append(s.Assignments, a)
	}
	for _, n := range d.Notifications {
		if n == nil {
			return nil, domain.ErrValidation
		}
		config, err := encodeConfigObject(n.Config, MaxConfigObjectBytes)
		if err != nil {
			return nil, &domain.ConfigItemError{Kind: "notification channel", ID: n.ID, Err: err}
		}
		s.NotificationChannels = append(s.NotificationChannels, ConfigChannel{ID: n.ID, Version: s.Revision, Type: n.Type, Name: n.Name, Active: n.Active, Config: config, TemplateID: n.TemplateID, IncludeAckURL: n.IncludeAckURL && !remote})
	}
	for _, template := range d.Templates {
		if template == nil {
			return nil, domain.ErrValidation
		}
		config, err := encodeConfigObject(template.Config, MaxTemplateConfigBytes)
		if err != nil {
			return nil, &domain.ConfigItemError{Kind: "notification template", ID: template.ID, Err: err}
		}
		s.NotificationTemplates = append(s.NotificationTemplates, ConfigTemplate{ID: template.ID, Version: s.Revision, Provider: template.Provider, Name: template.Name, TitleTemplate: template.TitleTemplate, BodyTemplate: template.BodyTemplate, Config: config})
	}
	for _, proxy := range d.Proxies {
		if proxy == nil || !configInt32(proxy.Port) || proxy.ID <= 0 {
			return nil, domain.ErrValidation
		}
		s.ProxyBindings = append(s.ProxyBindings, ConfigProxy{BindingKey: localProxyKey(proxy.ID), Version: s.Revision, Protocol: proxy.Protocol, Host: proxy.Host, Port: int32(proxy.Port), Auth: proxy.Auth, Username: proxy.Username, Password: proxy.Password, Active: proxy.Active})
	}
	unusable := map[int64]bool{}
	for _, entry := range d.Maintenance {
		w := entry.Window
		if w == nil {
			return nil, domain.ErrValidation
		}
		window := ConfigMaintenance{ID: w.ID, Active: w.Active, Strategy: w.Strategy, CronExpr: w.CronExpr, Duration: int32(min(max(w.Duration, 0), math.MaxInt32)), Timezone: usableMaintenanceTimezone(w.Timezone), MonitorIDs: sortedConfigList(entry.MonitorIDs)}
		if w.Strategy == "single" {
			start, end := configTime(w.StartDate), configTime(w.EndDate)
			window.StartDate, window.EndDate = &start, &end
		}
		// A window the hub never finds active must not stop the region from
		// applying the rest of its settings.
		if !usableMaintenanceWindow(window, d.EffectiveAt) {
			unusable[window.ID] = true
			continue
		}
		s.MaintenanceWindows = append(s.MaintenanceWindows, window)
	}
	for _, policy := range d.Policies {
		if policy == nil {
			return nil, domain.ErrValidation
		}
		p := ConfigEscalation{ID: policy.ID, Version: s.Revision, Enabled: policy.Enabled, Steps: []ConfigEscalationStep{}}
		for _, step := range policy.Steps {
			if !configInt32(step.StepOrder) || step.WaitMinutes < 0 || step.WaitMinutes > 7*24*60 {
				return nil, domain.ErrValidation
			}
			p.Steps = append(p.Steps, ConfigEscalationStep{Step: int32(step.StepOrder), DelaySeconds: int32(step.WaitMinutes * 60), NotificationIDs: sortedConfigList(step.NotificationIDs)})
		}
		slices.SortFunc(p.Steps, func(a, b ConfigEscalationStep) int { return compareConfigID(int64(a.Step), int64(b.Step)) })
		s.EscalationPolicies = append(s.EscalationPolicies, p)
	}
	if len(unusable) != 0 {
		for i := range s.Assignments {
			s.Assignments[i].MaintenanceIDs = slices.DeleteFunc(s.Assignments[i].MaintenanceIDs, func(id int64) bool { return unusable[id] })
		}
	}
	sortLocalSnapshot(&s)
	document, err := json.Marshal(s)
	if err != nil || len(document) > MaxConfigSnapshotBytes {
		return nil, domain.ErrValidation
	}
	if remote {
		if _, err := DecodeConfigSnapshot(document); err != nil {
			return nil, fmt.Errorf("invalid complete remote configuration: %w", domain.ErrValidation)
		}
		if err := validateEdgeRuntimeSnapshot(s); err != nil {
			return nil, err
		}
	} else if _, err := DecodeLocalConfigSnapshot(document); err != nil {
		return nil, fmt.Errorf("invalid complete local configuration: %w", domain.ErrValidation)
	}
	return document, nil
}

// usableMaintenanceTimezone falls back to UTC like the maintenance service does
// for a zone it cannot load. "Local" would mean a different time on every host.
func usableMaintenanceTimezone(name string) string {
	if _, err := time.LoadLocation(name); err != nil || strings.TrimSpace(name) == "" || name == "Local" || len(name) > 256 {
		return "UTC"
	}
	return name
}

// usableMaintenanceWindow applies the decoder's bounds and the schedule check
// every region repeats before it accepts a configuration.
func usableMaintenanceWindow(w ConfigMaintenance, effectiveAt time.Time) bool {
	data, err := json.Marshal(w)
	if err != nil {
		return false
	}
	if _, err := decodeConfigMaintenance(data); err != nil {
		return false
	}
	return validLocalConfigSchedule(w, effectiveAt)
}

func encodeLocalAssignment(a domain.ProbeConfigAssignment) (ConfigAssignment, error) {
	var out ConfigAssignment
	m := a.Monitor
	if m == nil || !configInt32(m.Interval) || !configInt32(m.RetryInterval) || !configInt32(m.MaxRetries) || !configInt32(m.ResendInterval) {
		return out, domain.ErrValidation
	}
	settings := m.Config
	if m.Type == "push" {
		// Inbound credentials remain hub-owned. Monitor creation also places
		// the token in Config, not only PushToken; never export either copy.
		settings = maps.Clone(settings)
		delete(settings, "push_token")
	}
	config, err := encodeConfigObject(settings, MaxConfigObjectBytes)
	if err != nil {
		return out, err
	}
	out = ConfigAssignment{MonitorID: m.ID, Generation: Decimal(a.Generation), Active: m.Active,
		Monitor: ConfigMonitor{Name: m.Name, Description: m.Description, Owner: m.Owner, EffectiveOwner: a.EffectiveOwner,
			Type: m.Type, Interval: int32(m.Interval), RetryInterval: int32(m.RetryInterval), MaxRetries: int32(m.MaxRetries), Timeout: m.Timeout,
			Config: config, AcceptedStatusCodes: append([]string{}, m.AcceptedStatusCodes...), UpsideDown: m.UpsideDown, TLSIgnore: m.TLSIgnore,
			CertExpiryNotify: m.CertExpiryNotify, ResendInterval: int32(m.ResendInterval), Tags: []ConfigTag{}},
		NotificationIDs: []int64{}, NotificationLinks: []ConfigNotificationLink{}, MaintenanceIDs: sortedConfigList(a.MaintenanceIDs),
		ResourceBindings: []ResourceBinding{}, EscalationPolicyID: a.EscalationPolicyID, RequiredCapabilities: []string{"checker." + m.Type + ".v1"},
	}
	for _, tag := range a.Tags {
		out.Monitor.Tags = append(out.Monitor.Tags, ConfigTag{Name: tag.Name, Value: tag.Value})
	}
	slices.SortFunc(out.Monitor.Tags, func(a, b ConfigTag) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	for _, link := range a.NotificationLinks {
		if link.MonitorID != m.ID {
			return out, domain.ErrValidation
		}
		out.NotificationIDs = append(out.NotificationIDs, link.NotificationID)
		out.NotificationLinks = append(out.NotificationLinks, ConfigNotificationLink{NotificationID: link.NotificationID, IncludeTarget: link.IncludeTarget})
	}
	slices.Sort(out.NotificationIDs)
	slices.SortFunc(out.NotificationLinks, func(a, b ConfigNotificationLink) int { return compareConfigID(a.NotificationID, b.NotificationID) })
	if m.ProxyID != nil {
		if *m.ProxyID <= 0 {
			return out, domain.ErrValidation
		}
		key := localProxyKey(*m.ProxyID)
		out.ProxyBindingKey = &key
	}
	// A positive assignment revision always travels for every desired mode.
	// Zero omits it so legacy definitions keep their exact bytes; a negative
	// value cannot name a stored set revision and rejects before serialization.
	if a.AssignmentRevision < 0 {
		return out, domain.ErrValidation
	}
	out.AssignmentRevision = Decimal(a.AssignmentRevision)
	// Only aggregate and both travel. Regional (and its empty legacy spelling)
	// stays omitted so existing regional documents do not change.
	switch a.AlertDelivery {
	case "", domain.AlertDeliveryRegional:
	case domain.AlertDeliveryAggregate, domain.AlertDeliveryBoth:
		out.AlertDelivery = a.AlertDelivery
	default:
		return out, domain.ErrValidation
	}
	return out, nil
}

func encodeConfigObject(value map[string]any, limit int) (json.RawMessage, error) {
	if value == nil {
		return json.RawMessage("{}"), nil
	}
	data, err := json.Marshal(value)
	if err != nil || len(data) > limit {
		return nil, domain.ErrValidation
	}
	return data, nil
}

func configInt32(value int) bool { return value >= 0 && int64(value) <= math.MaxInt32 }

func configTime(value time.Time) Timestamp { return Timestamp(value.UTC().Truncate(time.Microsecond)) }

func localProxyKey(id int64) string { return "proxy-" + strconv.FormatInt(id, 10) }

func proxyProtocol(proxies []*domain.Proxy, id *int64) (string, bool) {
	if id == nil {
		return "", false
	}
	for _, proxy := range proxies {
		if proxy != nil && proxy.ID == *id {
			return proxy.Protocol, true
		}
	}
	return "", false
}

func sortedConfigList(ids []int64) []int64 {
	result := append([]int64{}, ids...)
	slices.Sort(result)
	return result
}

func compareConfigID(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func sortLocalSnapshot(s *ConfigSnapshot) {
	slices.SortFunc(s.Assignments, func(a, b ConfigAssignment) int { return compareConfigID(a.MonitorID, b.MonitorID) })
	slices.SortFunc(s.NotificationChannels, func(a, b ConfigChannel) int { return compareConfigID(a.ID, b.ID) })
	slices.SortFunc(s.NotificationTemplates, func(a, b ConfigTemplate) int { return compareConfigID(a.ID, b.ID) })
	slices.SortFunc(s.MaintenanceWindows, func(a, b ConfigMaintenance) int { return compareConfigID(a.ID, b.ID) })
	slices.SortFunc(s.EscalationPolicies, func(a, b ConfigEscalation) int { return compareConfigID(a.ID, b.ID) })
	slices.SortFunc(s.ProxyBindings, func(a, b ConfigProxy) int {
		if a.BindingKey < b.BindingKey {
			return -1
		}
		if a.BindingKey > b.BindingKey {
			return 1
		}
		return 0
	})
}
