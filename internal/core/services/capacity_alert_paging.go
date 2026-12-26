package services

import (
	"fmt"
	"math"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// CapacityPagingInput is one trusted assignment's capacity paging context. The
// evaluation runs only at the source that owns the assignment.
type CapacityPagingInput struct {
	Config     *domain.EdgeResolvedConfig
	Monitor    *domain.Monitor
	ProbeID    string
	Assignment domain.EdgeResolvedAssignment
	Evidence   domain.ConditionEvidence
	Previous   *domain.MonitorCondition
	Prior      *domain.EdgeConditionState
	Incident   *domain.RegionalIncident
	// DroppedChannels and NobodyTold come from the same read as the open incident.
	DroppedChannels map[string][]int64
	NobodyTold      map[string]bool
	// Hold means that no page may be queued on this check.
	Hold  bool
	Now   time.Time
	NewID func() (string, error)
}

// EvaluateCapacityPaging decides the durable capacity paging work for one
// evaluated condition. Paging is level-triggered against the delivered cursor,
// exactly like the local MonitorConditionService: a confirmed warning or error
// the operator has not been told about pages, a changed warning/error re-pages
// under the same incident identity, and a confirmed recovery pages once and
// resolves the open incident. A page that was dropped before it was sent is
// raised again for the same incident. No provider I/O happens here.
//
// The cursor stays while a page cannot go out: on hold, or without an active
// channel. The page is then due at a later check. An open incident follows a
// changed state all the same, but on hold no incident opens or closes.
func EvaluateCapacityPaging(in CapacityPagingInput) (*domain.EdgeConditionAlertWork, error) {
	e, open := in.Evidence, in.Incident
	if in.Config == nil || in.Monitor == nil || in.NewID == nil {
		return nil, domain.ErrValidation
	}
	// Candidates never page: the local contract pages only after two-sample
	// confirmation. A state that is still due waits too while a check contradicts
	// it, because its page would carry the healthy measurement of that check.
	if e.EffectiveState == nil || e.ConsecutiveState != *e.EffectiveState {
		return nil, nil
	}
	want := *e.EffectiveState
	delivered := domain.ConditionState("")
	if in.Prior != nil {
		delivered = in.Prior.DeliveredState
	}
	previousState := domain.ConditionStateOK
	if in.Previous != nil && in.Previous.State != "" {
		previousState = in.Previous.State
	}
	problem := want != domain.ConditionStateOK
	told := delivered == domain.ConditionStateWarning || delivered == domain.ConditionStateError
	pending := problem && delivered != want
	recovery := !problem && (told || open != nil)
	restate := problem && open != nil && previousState != want
	repeat := problem && open != nil && len(in.DroppedChannels[open.SourceAlertID]) > 0
	if !pending && !recovery && !restate && !repeat || in.Hold && !restate {
		return nil, nil
	}
	if open == nil && recovery || open != nil && (open.Status != domain.AlertStatusFiring ||
		open.TransitionVersion == 0 || open.TransitionVersion == math.MaxInt64 || open.ConditionKind != e.Kind ||
		open.MonitorID != in.Monitor.ID || open.AssignmentGeneration != in.Assignment.Generation) {
		// A recovery page without its factually open incident is an inconsistent
		// cursor. Fail loudly instead of manufacturing a recovery identity.
		return nil, domain.ErrConflict
	}

	// The rendered snapshot reports the state plus the prior state the operator
	// knows, matching the local condition alert copy. A delayed page repeats its
	// own state on both sides, exactly as the local service renders it.
	content := &domain.EdgeConditionAlertContent{
		Kind: e.Kind, State: want, PreviousState: previousState,
		Used: e.Used, Limit: e.Limit, Percent: e.Percent, Threshold: e.Threshold,
		Unit: e.Unit, Resource: e.Resource, Scope: e.Scope, Source: e.Source,
		Message: e.Message, ObservedAt: e.ObservedAt.UTC(),
	}
	if recovery {
		content.Message = fmt.Sprintf("%s recovered to normal", conditionLabel(e.Resource, e.Kind))
		if e.Percent != nil {
			content.Message = fmt.Sprintf("%s recovered to %.1f%%", conditionLabel(e.Resource, e.Kind), *e.Percent)
		}
	}
	if !domain.ValidEdgeConditionAlertContent(content) {
		return nil, domain.ErrValidation
	}

	now := in.Now.UTC()
	work := &domain.EdgeConditionAlertWork{Content: content, DeliveredState: want}
	incident := open
	switch {
	case open == nil:
		id, err := in.NewID()
		if err != nil {
			return nil, err
		}
		incident = &domain.RegionalIncident{
			SourceAlertID: id, Scope: domain.IncidentScopeRegional, SubjectKind: domain.IncidentSubjectCapacity,
			ConditionKind: e.Kind, ProbeID: in.ProbeID, MonitorID: in.Monitor.ID,
			AssignmentGeneration: in.Assignment.Generation, Status: domain.AlertStatusFiring,
			TransitionVersion: 1, StartedAt: now, Reason: content.Message, ConfigRevision: in.Config.Metadata.Revision,
		}
		work.Incident = incident
	case restate || recovery:
		// A warning/error change keeps the incident identity and restates it.
		next := *open
		next.TransitionVersion++
		next.Reason, next.ConfigRevision = content.Message, in.Config.Metadata.Revision
		if recovery {
			next.Status, next.ResolvedAt = domain.AlertStatusResolved, &now
		}
		incident = &next
		work.Incident = incident
	}
	if work.Incident != nil && !domain.ValidCapacityIncident(work.Incident) {
		return nil, domain.ErrValidation
	}
	if !recovery {
		work.OpenAlertID = incident.SourceAlertID
	}

	links := in.Assignment.NotificationLinks
	switch {
	case in.Hold, recovery && !told: // a recovery is only news where the problem was
		links = nil
	case !pending && !recovery:
		links = droppedLinks(links, in.DroppedChannels[incident.SourceAlertID], in.NobodyTold[incident.SourceAlertID])
	}
	var err error
	work.Intents, err = alertIntents(in.Config, links, incident, domain.DeliveryEventCapacityCondition, now, in.NewID)
	if err != nil {
		return nil, err
	}
	if len(work.Intents) == 0 {
		if work.Incident == nil {
			return nil, nil
		}
		if pending {
			work.DeliveredState = delivered
		}
	}
	return work, nil
}

// CloseCapacityAlertForRemoval retires an open capacity incident administratively
// when its check is disabled: the incident resolves without any provider work,
// exactly like a certificate cursor retirement, and the current projection's
// omission clears the hub mirror.
func CloseCapacityAlertForRemoval(prior *domain.EdgeConditionState, probeID string, generation, revision int64, at time.Time) *domain.EdgeConditionAlertWork {
	if prior == nil || prior.Alert == nil {
		return nil
	}
	open := prior.Alert
	if open.Status != domain.AlertStatusFiring || open.TransitionVersion <= 0 || open.TransitionVersion == int64(^uint64(0)>>1) {
		// An inconsistent stored cursor must fail the commit loudly instead of
		// leaving an unreachable incident behind.
		return &domain.EdgeConditionAlertWork{}
	}
	now := at.UTC()
	resolved := *open
	resolved.Status = domain.AlertStatusResolved
	resolved.ResolvedAt = &now
	resolved.TransitionVersion++
	resolved.Reason = "capacity check disabled"
	resolved.ConfigRevision = revision
	return &domain.EdgeConditionAlertWork{Incident: &resolved, OpenAlertID: "", DeliveredState: prior.DeliveredState}
}
