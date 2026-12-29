package services

import (
	"context"
	"fmt"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// maxListedIncidents bounds how many resolved incidents one request returns.
const maxListedIncidents = 200

// ProbeAlertEntry contains safe attribution for one monitor's source incident.
type ProbeAlertEntry struct {
	Incident domain.RegionalIncident
	// Cause says what the check that opened the incident found. Only Recent
	// fills it; it is empty when that check is no longer stored.
	Cause    string
	Name     string
	Location string
}

// ProbeAlertService applies existing monitor visibility to regional incidents
// and persists commands without claiming suppression before a remote receipt.
type ProbeAlertService struct {
	access       *AccessService
	incidents    ports.ProbeIncidentRepository
	registry     ports.ProbeRegistryRepository
	installation ports.ProbeInstallationRepository
	commands     *ProbeCommandService
	receipts     ports.ProbeCommandRepository
	log          ports.RegionalIncidentLog
}

// NewProbeAlertService binds the existing source-incident and command lifecycles.
func NewProbeAlertService(access *AccessService, incidents ports.ProbeIncidentRepository, registry ports.ProbeRegistryRepository, installation ports.ProbeInstallationRepository, commands *ProbeCommandService, receipts ports.ProbeCommandRepository) *ProbeAlertService {
	return &ProbeAlertService{access: access, incidents: incidents, registry: registry, installation: installation, commands: commands, receipts: receipts}
}

// SetIncidentLog attaches the list people read and tidy up.
func (s *ProbeAlertService) SetIncidentLog(log ports.RegionalIncidentLog) { s.log = log }

func (s *ProbeAlertService) authorize(ctx context.Context, userID, monitorID int64) error {
	if s == nil || s.access == nil || s.incidents == nil || userID <= 0 || monitorID <= 0 {
		return ports.ErrNotFound
	}
	allowed, err := s.access.CanViewMonitor(ctx, userID, monitorID)
	if err != nil {
		return err
	}
	if !allowed {
		return ports.ErrNotFound
	}
	return nil
}

// List returns only the requested visible monitor's remote incidents.
func (s *ProbeAlertService) List(ctx context.Context, userID, monitorID int64) ([]ProbeAlertEntry, error) {
	if err := s.authorize(ctx, userID, monitorID); err != nil {
		return nil, err
	}
	rows, err := s.incidents.ListIncidentsByMonitor(ctx, monitorID)
	if err != nil {
		return nil, err
	}
	out := make([]ProbeAlertEntry, 0, len(rows))
	for _, row := range rows {
		if row.Scope != domain.IncidentScopeRegional || row.ProbeID == domain.LocalProbeID {
			continue
		}
		out = append(out, ProbeAlertEntry{Incident: row})
	}
	return out, s.label(ctx, out)
}

// label names the region of each incident.
func (s *ProbeAlertService) label(ctx context.Context, entries []ProbeAlertEntry) error {
	probes := make(map[string]*domain.Probe)
	for i := range entries {
		id := entries[i].Incident.ProbeID
		if probes[id] == nil {
			probe, err := s.registry.GetByID(ctx, id)
			if err != nil {
				return err
			}
			probes[id] = probe
		}
		entries[i].Name, entries[i].Location = probes[id].Name, probes[id].Location
	}
	return nil
}

// Recent returns a visible monitor's open incidents and its newest resolved ones
// up to limit, newest first, and how many resolved ones there are.
func (s *ProbeAlertService) Recent(ctx context.Context, userID, monitorID int64, limit int) ([]ProbeAlertEntry, int, error) {
	if err := s.authorize(ctx, userID, monitorID); err != nil {
		return nil, 0, err
	}
	if limit < 1 || limit > maxListedIncidents {
		return nil, 0, domain.ErrValidation
	}
	if s.log == nil {
		return nil, 0, domain.ErrInternal
	}
	rows, resolved, err := s.log.RecentIncidents(ctx, monitorID, limit)
	if err != nil {
		return nil, 0, err
	}
	out := make([]ProbeAlertEntry, len(rows))
	for i, row := range rows {
		out[i] = ProbeAlertEntry{Incident: row.RegionalIncident, Cause: row.Cause}
	}
	return out, resolved, s.label(ctx, out)
}

// Remove takes one resolved incident off the list. Open incidents return
// ErrConflict. The router admits administrators only.
func (s *ProbeAlertService) Remove(ctx context.Context, userID, monitorID int64, alertID string) error {
	if _, err := s.incident(ctx, userID, monitorID, alertID); err != nil {
		return err
	}
	if s.log == nil {
		return domain.ErrInternal
	}
	return s.log.DismissIncident(ctx, monitorID, alertID, time.Now().UTC())
}

// RemoveResolved takes every resolved incident off the list and says how many.
func (s *ProbeAlertService) RemoveResolved(ctx context.Context, userID, monitorID int64) (int64, error) {
	if err := s.authorize(ctx, userID, monitorID); err != nil {
		return 0, err
	}
	if s.log == nil {
		return 0, domain.ErrInternal
	}
	return s.log.DismissResolved(ctx, monitorID, time.Now().UTC())
}

func (s *ProbeAlertService) incident(ctx context.Context, userID, monitorID int64, alertID string) (*domain.RegionalIncident, error) {
	if err := s.authorize(ctx, userID, monitorID); err != nil {
		return nil, err
	}
	if !domain.ValidHubID(alertID) {
		return nil, domain.ErrValidation
	}
	incident, err := s.incidents.GetIncident(ctx, alertID)
	if err != nil {
		return nil, err
	}
	if incident.MonitorID != monitorID || incident.Scope != domain.IncidentScopeRegional || incident.ProbeID == domain.LocalProbeID {
		return nil, ports.ErrNotFound
	}
	return incident, nil
}

// Acknowledge queues an original-incident command using the authenticated actor.
func (s *ProbeAlertService) Acknowledge(ctx context.Context, userID, monitorID int64, alertID, commandID string, note *string) (*domain.ProbeCommand, error) {
	incident, err := s.incident(ctx, userID, monitorID, alertID)
	if err != nil {
		return nil, err
	}
	if incident.SubjectKind != domain.IncidentSubjectAvailability {
		return nil, domain.ErrValidation
	}
	if s.commands == nil || s.installation == nil {
		return nil, domain.ErrInternal
	}
	installation, err := s.installation.Get(ctx)
	if err != nil {
		return nil, err
	}
	return s.commands.IssueAcknowledgement(ctx, domain.ProbeAcknowledgementIssue{
		CommandID: commandID, HubID: installation.HubID, ProbeID: incident.ProbeID,
		SourceAlertID: incident.SourceAlertID, AssignmentGeneration: incident.AssignmentGeneration,
		RequestedBy: userID, ActorDisplayName: fmt.Sprintf("User %d", userID), Note: note, Lifetime: 24 * time.Hour,
	})
}

// Command returns a safe receipt only to its original requester or an admin who
// still has monitor visibility. A known UUID never widens access.
func (s *ProbeAlertService) Command(ctx context.Context, userID, monitorID int64, alertID, commandID string) (*domain.ProbeCommand, error) {
	incident, err := s.incident(ctx, userID, monitorID, alertID)
	if err != nil {
		return nil, err
	}
	if !domain.ValidHubID(commandID) {
		return nil, domain.ErrValidation
	}
	installation, err := s.installation.Get(ctx)
	if err != nil {
		return nil, err
	}
	command, err := s.receipts.GetCommand(ctx, installation.HubID, incident.ProbeID, commandID)
	if err != nil {
		return nil, err
	}
	if command.SourceAlertID == nil || *command.SourceAlertID != incident.SourceAlertID || command.Kind != "alert.ack" {
		return nil, ports.ErrNotFound
	}
	admin, err := s.access.IsAdmin(ctx, userID)
	if err != nil {
		return nil, err
	}
	if command.RequestedBy != userID && !admin {
		return nil, ports.ErrNotFound
	}
	return command, nil
}
