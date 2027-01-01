package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// Escalation policies, per-probe alert settings and incident timelines were
// added to version 2 documents later. All sections are optional: an older
// document has none of them, and an older hub ignores them.

// BackupEscalationPolicy is the export shape of one escalation ladder.
type BackupEscalationPolicy struct {
	ID          int64                  `json:"id"`
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Enabled     bool                   `json:"enabled"`
	Steps       []BackupEscalationStep `json:"steps"`
}

// BackupEscalationStep is one rung. WaitMinutes counts from the step before.
type BackupEscalationStep struct {
	StepOrder       int     `json:"step_order"`
	WaitMinutes     int     `json:"wait_minutes"`
	NotificationIDs []int64 `json:"notification_ids"`
}

// BackupMonitorEscalation assigns an escalation policy to a monitor.
type BackupMonitorEscalation struct {
	MonitorID int64 `json:"monitor_id"`
	PolicyID  int64 `json:"policy_id"`
}

// BackupGroupEscalation assigns an escalation policy to a monitor group.
type BackupGroupEscalation struct {
	GroupID  int64 `json:"group_id"`
	PolicyID int64 `json:"policy_id"`
}

// BackupProbeAlertChannels is the saved channel list of one probe, found by its
// stable key on restore.
type BackupProbeAlertChannels struct {
	ProbeKey string                    `json:"probe_key"`
	Channels []BackupProbeAlertChannel `json:"channels"`
}

// BackupProbeAlertChannel is one channel on a probe's list.
type BackupProbeAlertChannel struct {
	NotificationID int64 `json:"notification_id"`
	IncludeTarget  bool  `json:"include_target"`
}

// BackupProbeConnectionAlert holds the lost-connection settings of one probe,
// found by its stable key on restore.
type BackupProbeConnectionAlert struct {
	ProbeKey            string  `json:"probe_key"`
	Enabled             bool    `json:"enabled"`
	LostAfterSeconds    int32   `json:"lost_after_seconds"`
	RecoverAfterSeconds int32   `json:"recover_after_seconds"`
	ResendInterval      int32   `json:"resend_interval"`
	NotificationIDs     []int64 `json:"notification_ids"`
}

// BackupIncidentUpdate is one timeline entry of an incident.
type BackupIncidentUpdate struct {
	Status    domain.IncidentStatus `json:"status"`
	Content   string                `json:"content"`
	CreatedAt time.Time             `json:"created_at"`
}

// BackupNotIncluded names something that the exported items use, or that the
// install holds, but that is not in the file.
type BackupNotIncluded struct {
	Kind   string `json:"kind"`
	Name   string `json:"name,omitempty"`
	Count  int    `json:"count,omitempty"`
	Reason string `json:"reason"`
}

// ProbeAlertChannelStore reads and restores each remote probe's own alert
// channel list. Restore saves the first list of a probe, also of a disabled
// one, and returns ErrConflict when the probe already has a saved list.
type ProbeAlertChannelStore interface {
	Get(ctx context.Context, probeID string) (domain.ProbeAlertChannels, error)
	Restore(ctx context.Context, probeID string, channels []domain.ProbeAlertChannel) (domain.ProbeAlertChannels, error)
}

// ProbeWatchdogSettingsStore reads and restores each remote probe's
// lost-connection settings, with the same rule for Restore.
type ProbeWatchdogSettingsStore interface {
	Get(ctx context.Context, probeID string) (domain.ProbeWatchdogSettings, error)
	Restore(ctx context.Context, probeID string, settings domain.ProbeWatchdogSettings) (domain.ProbeWatchdogSettings, error)
}

// SetEscalationRepos attaches escalation policies and their assignments.
func (s *BackupService) SetEscalationRepos(policies ports.EscalationPolicyRepository, assignments ports.EscalationAssignmentRepository) {
	s.escalations, s.escalationAssignments = policies, assignments
}

// SetProbeAlertSettings attaches the stores of each probe's alert channels and
// lost-connection settings. Both need SetProbeRegistry.
func (s *BackupService) SetProbeAlertSettings(channels ProbeAlertChannelStore, watchdog ProbeWatchdogSettingsStore) {
	s.probeChannels, s.probeWatchdog = channels, watchdog
}

// SetIncidentUpdateRepo attaches the incident timelines.
func (s *BackupService) SetIncidentUpdateRepo(repo ports.IncidentUpdateRepository) {
	s.incidentUpdates = repo
}

// SetCronEvaluator lets a restore refuse a maintenance window whose schedule
// never starts.
func (s *BackupService) SetCronEvaluator(eval ports.CronEvaluator) {
	s.cronEval = eval
}

// backupChannels collects the channels that exported items use but that are not
// in the document, because another administrator owns them. Their settings hold
// credentials, so they are named and never exported for somebody else.
type backupChannels struct {
	exported map[int64]struct{}
	missing  map[int64]struct{}
}

func (c *backupChannels) use(id int64) {
	if _, ok := c.exported[id]; !ok {
		c.missing[id] = struct{}{}
	}
}

// exportEscalations adds the policies of this user and the ones assigned to an
// exported monitor or group, whoever created them.
func (s *BackupService) exportEscalations(ctx context.Context, userID int64, doc *BackupDocument, channels *backupChannels) error {
	if s.escalations == nil || s.escalationAssignments == nil {
		return nil
	}
	policies, err := s.escalations.List(ctx)
	if err != nil {
		return fmt.Errorf("backup export: list escalation policies: %w", err)
	}
	monitorIDs, groupIDs := map[int64]struct{}{}, map[int64]struct{}{}
	for _, m := range doc.Monitors {
		monitorIDs[m.ID] = struct{}{}
	}
	for _, g := range doc.MonitorGroups {
		groupIDs[g.ID] = struct{}{}
	}
	for _, p := range policies {
		used := p.UserID == userID
		assigned, err := s.escalationAssignments.ListMonitorsByPolicy(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("backup export: list monitors of escalation policy %d: %w", p.ID, err)
		}
		for _, id := range assigned {
			if _, ok := monitorIDs[id]; ok {
				used = true
				doc.MonitorEscalations = append(doc.MonitorEscalations, BackupMonitorEscalation{MonitorID: id, PolicyID: p.ID})
			}
		}
		if assigned, err = s.escalationAssignments.ListGroupsByPolicy(ctx, p.ID); err != nil {
			return fmt.Errorf("backup export: list groups of escalation policy %d: %w", p.ID, err)
		}
		for _, id := range assigned {
			if _, ok := groupIDs[id]; ok {
				used = true
				doc.GroupEscalations = append(doc.GroupEscalations, BackupGroupEscalation{GroupID: id, PolicyID: p.ID})
			}
		}
		if !used {
			continue
		}
		policy := BackupEscalationPolicy{ID: p.ID, Name: p.Name, Description: p.Description, Enabled: p.Enabled, Steps: []BackupEscalationStep{}}
		for _, step := range p.Steps {
			ids := append([]int64{}, step.NotificationIDs...)
			for _, id := range ids {
				channels.use(id)
			}
			policy.Steps = append(policy.Steps, BackupEscalationStep{StepOrder: step.StepOrder, WaitMinutes: step.WaitMinutes, NotificationIDs: ids})
		}
		doc.EscalationPolicies = append(doc.EscalationPolicies, policy)
	}
	return nil
}

// exportProbeAlertSettings adds the saved settings of the probes that are in the
// document. A probe without saved settings has nothing to export.
func (s *BackupService) exportProbeAlertSettings(ctx context.Context, doc *BackupDocument, channels *backupChannels) error {
	for _, p := range doc.Probes {
		if s.probeChannels != nil {
			list, err := s.probeChannels.Get(ctx, p.ID)
			if err != nil {
				return fmt.Errorf("backup export: alert channels of probe %s: %w", p.Key, err)
			}
			if len(list.Channels) > 0 {
				entry := BackupProbeAlertChannels{ProbeKey: p.Key, Channels: make([]BackupProbeAlertChannel, 0, len(list.Channels))}
				for _, channel := range list.Channels {
					channels.use(channel.NotificationID)
					entry.Channels = append(entry.Channels, BackupProbeAlertChannel(channel))
				}
				doc.ProbeAlertChannels = append(doc.ProbeAlertChannels, entry)
			}
		}
		if s.probeWatchdog != nil {
			settings, err := s.probeWatchdog.Get(ctx, p.ID)
			if err != nil {
				return fmt.Errorf("backup export: lost-connection settings of probe %s: %w", p.Key, err)
			}
			if settings.Revision > 0 {
				for _, id := range settings.NotificationIDs {
					channels.use(id)
				}
				doc.ProbeConnectionAlerts = append(doc.ProbeConnectionAlerts, BackupProbeConnectionAlert{
					ProbeKey: p.Key, Enabled: settings.Enabled,
					LostAfterSeconds: settings.LostAfterSeconds, RecoverAfterSeconds: settings.RecoverAfterSeconds,
					ResendInterval: settings.ResendInterval, NotificationIDs: append([]int64{}, settings.NotificationIDs...),
				})
			}
		}
	}
	return nil
}

// addReferencedGroups appends the folders of other administrators that hold this
// user's monitors or folders, up to the top. Without them a restore would have
// no place for those monitors. A folder carries no credentials.
func (s *BackupService) addReferencedGroups(ctx context.Context, groups []*domain.MonitorGroup, monitors []*domain.Monitor) ([]*domain.MonitorGroup, error) {
	known := make(map[int64]struct{}, len(groups))
	var wanted []int64
	for _, g := range groups {
		known[g.ID] = struct{}{}
		if g.ParentID != nil {
			wanted = append(wanted, *g.ParentID)
		}
	}
	for _, m := range monitors {
		if m.GroupID != nil {
			wanted = append(wanted, *m.GroupID)
		}
	}
	for len(wanted) > 0 {
		id := wanted[0]
		wanted = wanted[1:]
		if _, ok := known[id]; ok {
			continue
		}
		known[id] = struct{}{}
		g, err := s.groups.GetByID(ctx, id)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("backup export: monitor group %d: %w", id, err)
		}
		groups = append(groups, g)
		if g.ParentID != nil {
			wanted = append(wanted, *g.ParentID)
		}
	}
	return groups, nil
}

// notIncluded names what the document leaves out: items of other administrators
// that exported items use, and how much else there is.
func (s *BackupService) notIncluded(ctx context.Context, userID int64, doc *BackupDocument, channels *backupChannels) ([]BackupNotIncluded, error) {
	const foreign = "belongs to another administrator and holds credentials; export it from that account"
	var out []BackupNotIncluded
	add := func(kind, name, reason string) {
		out = append(out, BackupNotIncluded{Kind: kind, Name: name, Reason: reason})
	}

	all, err := s.monitors.List(ctx, ports.MonitorFilter{})
	if err != nil {
		return nil, fmt.Errorf("backup export: list all monitors: %w", err)
	}
	if others := len(all) - len(doc.Monitors); others > 0 {
		out = append(out, BackupNotIncluded{Kind: "monitor", Count: others, Reason: "belong to other users; each administrator exports their own"})
	}

	ids := make([]int64, 0, len(channels.missing))
	for id := range channels.missing {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		n, err := s.notifications.GetByID(ctx, id)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("backup export: notification %d: %w", id, err)
		}
		add("notification", n.Name, foreign)
	}

	proxies := map[int64]struct{}{}
	for _, p := range doc.Proxies {
		proxies[p.ID] = struct{}{}
	}
	windows := map[int64]struct{}{}
	for _, mw := range doc.MaintenanceWindows {
		windows[mw.ID] = struct{}{}
	}
	for _, m := range doc.Monitors {
		if m.ProxyID != nil {
			if _, ok := proxies[*m.ProxyID]; !ok {
				proxies[*m.ProxyID] = struct{}{}
				p, err := s.proxies.GetByID(ctx, *m.ProxyID)
				if err != nil && !isNotFound(err) {
					return nil, fmt.Errorf("backup export: proxy %d: %w", *m.ProxyID, err)
				}
				if err == nil {
					add("proxy", p.Host, foreign)
				}
			}
		}
		covering, err := s.maintMonitors.ListByMonitor(ctx, m.ID)
		if err != nil {
			return nil, fmt.Errorf("backup export: maintenance windows of monitor %d: %w", m.ID, err)
		}
		for _, mw := range covering {
			if _, ok := windows[mw.ID]; !ok && mw.UserID != userID {
				windows[mw.ID] = struct{}{}
				add("maintenance", mw.Title, "belongs to another user; export it from that account")
			}
		}
	}
	return out, nil
}

// restoreEscalations creates the document's policies and assigns them to the
// monitors and groups that were imported.
func (s *BackupService) restoreEscalations(ctx context.Context, userID int64, doc *BackupDocument, ids backupIDs, summary *ImportSummary) {
	if len(doc.EscalationPolicies)+len(doc.MonitorEscalations)+len(doc.GroupEscalations) == 0 {
		return
	}
	if s.escalations == nil || s.escalationAssignments == nil {
		summary.skip("escalation_policy", 0, "", "escalation policies are not enabled on this install")
		return
	}
	policies := map[int64]int64{}
	for _, bp := range doc.EscalationPolicies {
		name := usableConfigName(bp.Name, "Escalation policy", bp.ID, true)
		p := &domain.EscalationPolicy{UserID: userID, Name: name, Description: bp.Description, Enabled: bp.Enabled}
		lost := 0
		for _, step := range bp.Steps {
			mapped := ids.channels(step.NotificationIDs)
			lost += len(step.NotificationIDs) - len(mapped)
			p.Steps = append(p.Steps, domain.EscalationStep{StepOrder: step.StepOrder, WaitMinutes: step.WaitMinutes, NotificationIDs: mapped})
		}
		// A step without a channel cannot be saved. Its wait goes to the next
		// step, so that the later steps keep their time.
		p = usableConfigPolicy(p, true)
		if err := normalizeEscalationPolicy(p); err != nil {
			summary.skip("escalation_policy", bp.ID, name, err.Error())
			continue
		}
		if err := s.escalations.Create(ctx, p); err != nil {
			summary.skip("escalation_policy", bp.ID, name, err.Error())
			continue
		}
		policies[bp.ID] = p.ID
		summary.EscalationPoliciesCreated++
		if lost > 0 {
			reason := fmt.Sprintf("%d channel(s) of its steps are not in this backup or were not imported", lost)
			if len(p.Steps) == 0 {
				reason += "; the policy has no step left and sends nothing until you add one"
			}
			summary.skip("escalation_step_channel", bp.ID, name, reason)
		}
	}
	assign := func(kind string, policy int64, target map[int64]int64, source int64, save func(ctx context.Context, id, policyID int64) error) {
		newPolicy, okP := policies[policy]
		newTarget, okT := target[source]
		if !okP || !okT {
			summary.skip(kind, source, "", "the policy or what it was assigned to was not imported")
			return
		}
		if err := save(ctx, newTarget, newPolicy); err != nil {
			summary.skip(kind, source, "", err.Error())
			return
		}
		summary.EscalationAssignmentsCreated++
	}
	for _, link := range doc.MonitorEscalations {
		assign("monitor_escalation", link.PolicyID, ids.monitors, link.MonitorID, s.escalationAssignments.AssignMonitor)
	}
	for _, link := range doc.GroupEscalations {
		assign("group_escalation", link.PolicyID, ids.groups, link.GroupID, s.escalationAssignments.AssignGroup)
	}
}

// restoreProbeAlertSettings saves each probe's alert channels and
// lost-connection settings on the probe with the same key. Settings that the
// probe already has are kept: an import never overwrites.
func (s *BackupService) restoreProbeAlertSettings(ctx context.Context, doc *BackupDocument, probeByKey map[string]string, ids backupIDs, summary *ImportSummary) {
	probe := func(key string) (string, error) {
		if s.probeRegistry == nil {
			return "", errors.New("probes are not available on this install")
		}
		if id, ok := probeByKey[key]; ok && id != domain.LocalProbeID {
			return id, nil
		}
		p, err := s.probeRegistry.GetByKey(ctx, key)
		if isNotFound(err) || err == nil && p.Kind != domain.ProbeKindRemote {
			return "", errors.New("no probe with this key is registered on this hub")
		}
		if err != nil {
			return "", err
		}
		return p.ID, nil
	}
	reason := func(err error) string {
		if errors.Is(err, ports.ErrConflict) || errors.Is(err, domain.ErrConflict) {
			return "the probe already has its own settings; they were kept"
		}
		return err.Error()
	}
	const lostChannels = "%d channel(s) are not in this backup or were not imported"

	for _, entry := range doc.ProbeAlertChannels {
		const kind = "probe_alert_channels"
		id, err := probe(entry.ProbeKey)
		if err == nil && s.probeChannels == nil {
			err = errors.New("probe alert channels are not available on this install")
		}
		if err != nil {
			summary.skip(kind, 0, entry.ProbeKey, err.Error())
			continue
		}
		var list []domain.ProbeAlertChannel
		for _, channel := range entry.Channels {
			if newID, ok := ids.notifications[channel.NotificationID]; ok {
				list = append(list, domain.ProbeAlertChannel{NotificationID: newID, IncludeTarget: channel.IncludeTarget})
			}
		}
		if lost := len(entry.Channels) - len(list); lost > 0 {
			note := fmt.Sprintf(lostChannels, lost)
			if len(list) == 0 {
				note += "; the probe uses the channels of each monitor"
			}
			summary.skip(kind, 0, entry.ProbeKey, note)
		}
		if len(list) == 0 {
			continue
		}
		if _, err := s.probeChannels.Restore(ctx, id, list); err != nil {
			summary.skip(kind, 0, entry.ProbeKey, reason(err))
			continue
		}
		summary.ProbeAlertChannelsRestored++
	}

	for _, entry := range doc.ProbeConnectionAlerts {
		const kind = "probe_connection_alert"
		id, err := probe(entry.ProbeKey)
		if err == nil && s.probeWatchdog == nil {
			err = errors.New("lost-connection settings are not available on this install")
		}
		if err != nil {
			summary.skip(kind, 0, entry.ProbeKey, err.Error())
			continue
		}
		settings := domain.ProbeWatchdogSettings{
			Enabled: entry.Enabled, LostAfterSeconds: entry.LostAfterSeconds, RecoverAfterSeconds: entry.RecoverAfterSeconds,
			ResendInterval: entry.ResendInterval, NotificationIDs: ids.channels(entry.NotificationIDs),
		}
		// A shorter interval could be saved before; the hub treats it as the minimum.
		if settings.LostAfterSeconds > 0 && settings.LostAfterSeconds < domain.MinProbeLostAfterSeconds {
			settings.LostAfterSeconds = domain.MinProbeLostAfterSeconds
			summary.adjust(kind, 0, entry.ProbeKey, changedFields("lost_after_seconds"))
		}
		if _, err := s.probeWatchdog.Restore(ctx, id, settings); err != nil {
			summary.skip(kind, 0, entry.ProbeKey, reason(err))
			continue
		}
		summary.ProbeConnectionAlertsRestored++
		if lost := len(entry.NotificationIDs) - len(settings.NotificationIDs); lost > 0 {
			summary.skip(kind, 0, entry.ProbeKey, fmt.Sprintf(lostChannels, lost))
		}
	}
}

// restoreIncidentTimeline writes the entries as they were. It uses the
// repository, so no subscriber is mailed about an old incident.
func (s *BackupService) restoreIncidentTimeline(ctx context.Context, inc *domain.Incident, updates []BackupIncidentUpdate, summary *ImportSummary) {
	if len(updates) == 0 {
		return
	}
	if s.incidentUpdates == nil {
		summary.skip("incident_update", 0, inc.Title, "incident timelines are not enabled on this install")
		return
	}
	for _, bu := range updates {
		status := domain.NormalizeIncidentStatus(string(bu.Status))
		if !domain.ValidIncidentStatus(status) {
			summary.skip("incident_update", 0, inc.Title, fmt.Sprintf("unknown timeline status %q", bu.Status))
			continue
		}
		update := &domain.IncidentUpdate{
			IncidentID: inc.ID, StatusPageID: inc.StatusPageID, Status: status,
			Content: bu.Content, CreatedAt: bu.CreatedAt.UTC(),
		}
		if err := s.incidentUpdates.Create(ctx, update); err != nil {
			summary.skip("incident_update", 0, inc.Title, err.Error())
			continue
		}
		summary.IncidentUpdatesCreated++
	}
}

// backupIDs maps source IDs of a document to the items this import created.
type backupIDs struct {
	notifications, monitors, groups map[int64]int64
}

// channels maps the channels that were imported and leaves out the others.
func (b backupIDs) channels(source []int64) []int64 {
	out := make([]int64, 0, len(source))
	for _, id := range source {
		if mapped, ok := b.notifications[id]; ok {
			out = append(out, mapped)
		}
	}
	return out
}

func (s *ImportSummary) skip(kind string, id int64, name, reason string) {
	s.Skipped = append(s.Skipped, ImportSkipped{Kind: kind, ID: id, Name: name, Reason: reason})
}

func (s *ImportSummary) adjust(kind string, id int64, name, reason string) {
	s.Adjusted = append(s.Adjusted, ImportSkipped{Kind: kind, ID: id, Name: name, Reason: reason})
}

// detachMissingParents makes a folder whose parent is not in the document a top
// folder. Older exports left out the folders of other administrators, and a
// missing folder must not take the monitors below it along.
func detachMissingParents(groups []BackupMonitorGroup, summary *ImportSummary) {
	known := make(map[int64]struct{}, len(groups))
	for _, g := range groups {
		known[g.ID] = struct{}{}
	}
	for i := range groups {
		if groups[i].ParentID == nil {
			continue
		}
		if _, ok := known[*groups[i].ParentID]; !ok {
			groups[i].ParentID = nil
			summary.skip("monitor_group_parent", groups[i].ID, groups[i].Name, "its parent group is not in this backup; the group is now at the top level")
		}
	}
}
