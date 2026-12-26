package probe

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// EdgeConfigDecoder validates the M4 pull-checker runtime. Features without
// an execution owner (certificate paging, remote
// escalation) fail explicitly until they have one.
type EdgeConfigDecoder struct {
	validators    *LocalConfigValidator
	resources     *LocalResourceBindings
	referenceOnly bool
}

var _ ports.EdgeConfigDecoder = (*EdgeConfigDecoder)(nil)

// NewEdgeConfigDecoder accepts the actual installed checker and sender lookups.
func NewEdgeConfigDecoder(checker func(string) (ports.Checker, bool), sender func(string) (ports.NotificationSender, bool), resources ...*LocalResourceBindings) *EdgeConfigDecoder {
	d := &EdgeConfigDecoder{validators: NewLocalConfigValidator(checker, sender)}
	if len(resources) == 1 {
		d.resources = resources[0]
	}
	return d
}

// NewHubConfigDecoder validates remote snapshot references for publication,
// receipts and replay. It never resolves probe-local endpoints and must not be
// used to activate or execute an edge configuration.
func NewHubConfigDecoder(checker func(string) (ports.Checker, bool), sender func(string) (ports.NotificationSender, bool)) *EdgeConfigDecoder {
	return &EdgeConfigDecoder{validators: NewLocalConfigValidator(checker, sender), referenceOnly: true}
}

// DecodeEdge validates both graph references and extension semantics, then maps
// the explicit wire whitelist into runtime data. No checker or provider runs here.
func (d *EdgeConfigDecoder) DecodeEdge(ctx context.Context, document []byte, target domain.ProbeConfigTarget) (*domain.EdgeResolvedConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d == nil || d.validators == nil || d.validators.checker == nil || d.validators.sender == nil || !domain.ValidProbeConfigTarget(target) || target.ProbeID == domain.LocalProbeID {
		return nil, domain.ErrValidation
	}
	s, err := DecodeConfigSnapshot(document)
	if err != nil || s.HubID != target.HubID || s.ProbeID != target.ProbeID {
		return nil, domain.ErrValidation
	}
	if err := validateEdgeRuntimeSnapshot(s); err != nil {
		return nil, err
	}
	if !d.referenceOnly {
		for _, a := range s.Assignments {
			for _, binding := range a.ResourceBindings {
				if _, err := d.resources.resolve(binding); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := d.validators.validateSnapshot(ctx, s); err != nil {
		return nil, err
	}
	metadata, err := (ConfigInspector{}).Inspect(document, target)
	if err != nil {
		return nil, err
	}
	out := &domain.EdgeResolvedConfig{Metadata: metadata, Assignments: make([]domain.EdgeResolvedAssignment, 0, len(s.Assignments)), Channels: make(map[int64]domain.EdgeResolvedChannel), Templates: make(map[int64]*domain.NotificationTemplate), Maintenance: make(map[int64]*domain.MaintenanceWindow), Policies: make(map[int64]*domain.EscalationPolicy)}
	out.Watchdog = resolvedConfigWatchdog(s.Watchdog)
	if s.Probe != nil {
		out.Probe = domain.ProbeDisplay{Name: s.Probe.Name, Location: s.Probe.Location}
	}
	proxies := resolvedConfigProxies(s.ProxyBindings)
	for _, a := range s.Assignments {
		monitor, err := resolvedConfigMonitor(a)
		if err != nil {
			return nil, err
		}
		if a.Monitor.Type == "docker" && !d.referenceOnly {
			endpoint, err := d.resources.resolve(a.ResourceBindings[0])
			if err != nil {
				return nil, err
			}
			monitor.Config["docker_daemon"] = endpoint
		}
		resolved := domain.EdgeResolvedAssignment{Monitor: monitor, Generation: int64(a.Generation), AssignmentRevision: int64(a.AssignmentRevision), DesiredAlertDelivery: a.AlertDelivery, EffectiveOwner: a.Monitor.EffectiveOwner, MaintenanceIDs: slices.Clone(a.MaintenanceIDs), EscalationPolicyID: a.EscalationPolicyID}
		for _, tag := range a.Monitor.Tags {
			resolved.Tags = append(resolved.Tags, domain.ProbeConfigTag{Name: tag.Name, Value: tag.Value})
		}
		for _, link := range a.NotificationLinks {
			resolved.NotificationLinks = append(resolved.NotificationLinks, domain.MonitorNotification{MonitorID: a.MonitorID, NotificationID: link.NotificationID, IncludeTarget: link.IncludeTarget})
		}
		if a.ProxyBindingKey != nil {
			resolved.Proxy = proxies[*a.ProxyBindingKey]
		}
		out.Assignments = append(out.Assignments, resolved)
	}
	for _, c := range s.NotificationChannels {
		config, err := configExtensionObject(c.Config)
		if err != nil {
			return nil, domain.ErrValidation
		}
		out.Channels[c.ID] = domain.EdgeResolvedChannel{Version: int64(c.Version), Notification: &domain.Notification{ID: c.ID, Name: c.Name, Type: c.Type, Active: c.Active, Config: config, TemplateID: c.TemplateID, IncludeAckURL: c.IncludeAckURL}}
	}
	for _, t := range s.NotificationTemplates {
		config, err := configExtensionObject(t.Config)
		if err != nil {
			return nil, domain.ErrValidation
		}
		out.Templates[t.ID] = &domain.NotificationTemplate{ID: t.ID, Name: t.Name, Provider: t.Provider, TitleTemplate: t.TitleTemplate, BodyTemplate: t.BodyTemplate, Config: config}
	}
	for _, w := range s.MaintenanceWindows {
		window := &domain.MaintenanceWindow{ID: w.ID, Active: w.Active, Strategy: w.Strategy, CronExpr: w.CronExpr, Duration: int(w.Duration), Timezone: w.Timezone}
		if w.StartDate != nil {
			window.StartDate = time.Time(*w.StartDate).UTC()
		}
		if w.EndDate != nil {
			window.EndDate = time.Time(*w.EndDate).UTC()
		}
		out.Maintenance[w.ID] = window
	}
	for _, p := range s.EscalationPolicies {
		out.Policies[p.ID] = resolvedConfigPolicy(p)
	}
	return out, ctx.Err()
}

func resolvedConfigMonitor(a ConfigAssignment) (*domain.Monitor, error) {
	config, err := configExtensionObject(a.Monitor.Config)
	if err != nil {
		return nil, domain.ErrValidation
	}
	m := a.Monitor
	return &domain.Monitor{ID: a.MonitorID, Name: m.Name, Description: m.Description, Owner: m.Owner, Type: m.Type, Active: a.Active, Interval: int(m.Interval), RetryInterval: int(m.RetryInterval), MaxRetries: int(m.MaxRetries), Timeout: m.Timeout, Config: config, AcceptedStatusCodes: slices.Clone(m.AcceptedStatusCodes), UpsideDown: m.UpsideDown, ResendInterval: int(m.ResendInterval), TLSIgnore: m.TLSIgnore, CertExpiryNotify: m.CertExpiryNotify}, nil
}

func resolvedConfigProxies(bindings []ConfigProxy) map[string]*domain.Proxy {
	proxies := make(map[string]*domain.Proxy, len(bindings))
	for _, p := range bindings {
		proxies[p.BindingKey] = &domain.Proxy{Protocol: p.Protocol, Host: p.Host, Port: int(p.Port), Auth: p.Auth, Username: p.Username, Password: p.Password, Active: p.Active}
	}
	return proxies
}

func resolvedConfigPolicy(p ConfigEscalation) *domain.EscalationPolicy {
	policy := &domain.EscalationPolicy{ID: p.ID, Enabled: p.Enabled}
	for _, step := range p.Steps {
		policy.Steps = append(policy.Steps, domain.EscalationStep{PolicyID: p.ID, StepOrder: int(step.Step), WaitMinutes: int(step.DelaySeconds) / 60, NotificationIDs: slices.Clone(step.NotificationIDs)})
	}
	return policy
}

func validateEdgeRuntimeSnapshot(s ConfigSnapshot) error {
	if s.Watchdog.Enabled && s.Probe == nil {
		return fmt.Errorf("enabled connection watchdog requires probe metadata: %w", domain.ErrValidation)
	}
	proxies := make(map[string]ConfigProxy, len(s.ProxyBindings))
	for _, proxy := range s.ProxyBindings {
		proxies[proxy.BindingKey] = proxy
	}
	for _, a := range s.Assignments {
		if a.Monitor.Type == "docker" {
			config, err := configExtensionObject(a.Monitor.Config)
			if err != nil {
				return err
			}
			// Only container identity travels from hub to edge. The daemon is
			// exclusively selected by the local binding, with no fallback.
			for key := range config {
				if key != "container" {
					return domain.ErrValidation
				}
			}
		}
		// Certificate paging is supported: the source evaluates its own accepted
		// assignment, holds the delivered-threshold cursor and sends through its own
		// durable outbox. Enabled escalation policies are too: the source runs the
		// accepted ladder and acknowledgement cancels it.
		if a.ProxyBindingKey != nil {
			proxy, ok := proxies[*a.ProxyBindingKey]
			if !ok || !checker.ProxyCapable(a.Monitor.Type) || !checker.SupportedProxyProtocol(proxy.Protocol) || !containsCapability(a.RequiredCapabilities, checker.ProxyCapabilityName(proxy.Protocol)) {
				return fmt.Errorf("proxy binding is not executable on this assignment: %w", ErrUnsupportedCapability)
			}
		}
	}
	// Public acknowledgement URLs stay off. Remote incidents are acknowledged by
	// an authenticated hub command, which the source applies to the incident it owns.
	for _, c := range s.NotificationChannels {
		if c.IncludeAckURL {
			return fmt.Errorf("remote acknowledgement links are unavailable in this build: %w", ErrUnsupportedCapability)
		}
	}
	return nil
}
