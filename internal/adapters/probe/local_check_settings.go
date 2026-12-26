package probe

import (
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.LocalProbeConfigCheckReader = LocalConfigEncoder{}

// LocalChecks keeps no target settings, because they can contain credentials. The digest
// is enough to compare them.
func (LocalConfigEncoder) LocalChecks(document []byte, target domain.ProbeConfigTarget) (map[int64]domain.LocalCheckSettings, error) {
	snapshot, err := DecodeLocalConfigSnapshot(document)
	if err != nil || snapshot.HubID != target.HubID || snapshot.ProbeID != target.ProbeID {
		return nil, domain.ErrValidation
	}
	proxies := resolvedConfigProxies(snapshot.ProxyBindings)
	channels := make(map[int64]bool, len(snapshot.NotificationChannels))
	for _, channel := range snapshot.NotificationChannels {
		channels[channel.ID] = channel.Active
	}
	escalations := make(map[int64]*domain.EscalationStep, len(snapshot.EscalationPolicies))
	for _, policy := range snapshot.EscalationPolicies {
		if policy.Enabled && len(policy.Steps) > 0 {
			escalations[policy.ID] = &resolvedConfigPolicy(policy).Steps[0]
		}
	}
	checks := make(map[int64]domain.LocalCheckSettings, len(snapshot.Assignments))
	for _, assignment := range snapshot.Assignments {
		if !assignment.Active {
			continue
		}
		monitor, err := resolvedConfigMonitor(assignment)
		if err != nil {
			return nil, err
		}
		var proxy *domain.Proxy
		if assignment.ProxyBindingKey != nil {
			proxy = proxies[*assignment.ProxyBindingKey]
		}
		digest, err := domain.CheckDigest(monitor, proxy)
		if err != nil {
			return nil, err
		}
		monitor.Config, monitor.AcceptedStatusCodes = nil, nil
		check := domain.LocalCheckSettings{Revision: int64(snapshot.Revision), Generation: int64(assignment.Generation), Digest: digest, Monitor: *monitor}
		for _, link := range assignment.NotificationLinks {
			if channels[link.NotificationID] {
				check.NotificationIDs = append(check.NotificationIDs, link.NotificationID)
			}
		}
		if assignment.EscalationPolicyID != nil {
			check.Escalation = escalations[*assignment.EscalationPolicyID]
		}
		checks[assignment.MonitorID] = check
	}
	return checks, nil
}
