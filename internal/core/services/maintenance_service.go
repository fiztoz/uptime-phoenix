package services

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// maintenanceAnnouncementNotifier is implemented by Track B's subscription
// service. After a successful create/reschedule and committed monitor links,
// MaintenanceService invokes it best-effort. Optional — nil means no fan-out.
type maintenanceAnnouncementNotifier interface {
	NotifyMaintenanceScheduled(
		ctx context.Context,
		window *domain.MaintenanceWindow,
		monitorIDs []int64,
	) error
}

// MaintenanceService handles maintenance window CRUD and activation.
type MaintenanceService struct {
	repo     ports.MaintenanceRepository
	linkRepo ports.MaintenanceWindowMonitorRepository
	cronEval ports.CronEvaluator
	announce maintenanceAnnouncementNotifier
}

// NewMaintenanceService creates a new MaintenanceService.
func NewMaintenanceService(repo ports.MaintenanceRepository, linkRepo ports.MaintenanceWindowMonitorRepository, cronEval ports.CronEvaluator) *MaintenanceService {
	return &MaintenanceService{repo: repo, linkRepo: linkRepo, cronEval: cronEval}
}

// SetAnnouncementNotifier wires best-effort fan-out after create/reschedule.
// Track B's status-page subscription service satisfies this interface.
func (s *MaintenanceService) SetAnnouncementNotifier(n maintenanceAnnouncementNotifier) {
	s.announce = n
}

// Create creates a new maintenance window after validating timezone.
func (s *MaintenanceService) Create(ctx context.Context, mw *domain.MaintenanceWindow) error {
	if err := s.validateWindow(mw); err != nil {
		return err
	}
	return s.repo.Create(ctx, mw)
}

func (s *MaintenanceService) validateWindow(mw *domain.MaintenanceWindow) error {
	return ValidateMaintenanceWindow(mw, s.cronEval)
}

// ValidateMaintenanceWindow normalizes a window and refuses one that could never
// apply. It also asks the scheduler whether a cron expression can start, so a
// typing mistake is refused instead of leaving a window that never applies. A
// nil cronEval skips that last question.
func ValidateMaintenanceWindow(mw *domain.MaintenanceWindow, cronEval ports.CronEvaluator) error {
	if err := normalizeAndValidateWindow(mw); err != nil {
		return err
	}
	checker, ok := cronEval.(ports.CronScheduleChecker)
	if mw.Strategy == "cron" && ok && !checker.StartsEver(mw.CronExpr, time.Now().UTC(), locationForTimezone(mw.Timezone)) {
		return fmt.Errorf("%w: cron_expr is not a schedule that ever starts", domain.ErrValidation)
	}
	return nil
}

// normalizeAndValidateWindow forces UTC bounds, defaults empty timezone to UTC,
// and rejects invalid IANA names with domain.ErrValidation.
func normalizeAndValidateWindow(mw *domain.MaintenanceWindow) error {
	normalizeWindowDates(mw)
	tz := mw.Timezone
	if tz == "" {
		tz = "UTC"
		mw.Timezone = tz
	}
	// "Local" would mean a different time on every host.
	if _, err := time.LoadLocation(tz); err != nil || tz == "Local" {
		return fmt.Errorf("%w: invalid timezone %q", domain.ErrValidation, mw.Timezone)
	}
	return validateWindowShape(mw)
}

// validateWindowShape rejects windows IsActive could never match (GitHub
// #118): an unknown strategy, a single window whose end is not after its
// start, or a cron window without an expression or a positive duration. An
// empty strategy means "single", the column default.
func validateWindowShape(mw *domain.MaintenanceWindow) error {
	if mw.Strategy == "" {
		mw.Strategy = "single"
	}
	switch mw.Strategy {
	case "single":
		if mw.StartDate.IsZero() || mw.EndDate.IsZero() {
			return fmt.Errorf("%w: single maintenance windows need start_date and end_date", domain.ErrValidation)
		}
		if !mw.EndDate.After(mw.StartDate) {
			return fmt.Errorf("%w: end_date must be after start_date", domain.ErrValidation)
		}
	case "cron":
		if strings.TrimSpace(mw.CronExpr) == "" {
			return fmt.Errorf("%w: cron maintenance windows need cron_expr", domain.ErrValidation)
		}
		if mw.Duration <= 0 || mw.Duration > domain.MaxConfigMinutes {
			return fmt.Errorf("%w: cron maintenance windows need a positive duration (minutes)", domain.ErrValidation)
		}
	default:
		return fmt.Errorf("%w: unknown maintenance strategy %q (want single or cron)", domain.ErrValidation, mw.Strategy)
	}
	return nil
}

// normalizeWindowDates forces the window bounds to UTC before they are persisted.
//
// The web form already sends UTC (it does `new Date(local).toISOString()`), but an
// API-key script or an imported backup can hand us an offset-bearing timestamp, and
// SQLite stores whatever wall-clock the value carries. Mixing zones in the column
// would break the moment anything filters on it in SQL. See AGENTS.md rule 6.
func normalizeWindowDates(mw *domain.MaintenanceWindow) {
	if !mw.StartDate.IsZero() {
		mw.StartDate = mw.StartDate.UTC()
	}
	if !mw.EndDate.IsZero() {
		mw.EndDate = mw.EndDate.UTC()
	}
}

// GetByID retrieves a maintenance window by its ID.
func (s *MaintenanceService) GetByID(ctx context.Context, id int64) (*domain.MaintenanceWindow, error) {
	return s.repo.GetByID(ctx, id)
}

// List retrieves all maintenance windows for a user.
func (s *MaintenanceService) List(ctx context.Context, userID int64) ([]*domain.MaintenanceWindow, error) {
	return s.repo.List(ctx, userID)
}

// ListAll retrieves every maintenance window in the install. Callers must have
// checked that the principal is an admin or holds the can_manage_maintenance
// capability — this method performs no authorization of its own.
func (s *MaintenanceService) ListAll(ctx context.Context) ([]*domain.MaintenanceWindow, error) {
	return s.repo.ListAll(ctx)
}

// ListForMonitors returns the maintenance windows covering any of the given
// monitors, deduplicated and ordered by id.
//
// This is the read-only view a non-admin WITHOUT the can_manage_maintenance
// capability gets: the windows that affect the monitors they can see, and nothing
// else. Pass the caller's visible-monitor set — an empty set yields an empty list.
func (s *MaintenanceService) ListForMonitors(ctx context.Context, monitorIDs []int64) ([]*domain.MaintenanceWindow, error) {
	byID := make(map[int64]*domain.MaintenanceWindow)
	for _, monitorID := range monitorIDs {
		windows, err := s.linkRepo.ListByMonitor(ctx, monitorID)
		if err != nil {
			return nil, err
		}
		for _, w := range windows {
			byID[w.ID] = w
		}
	}
	out := make([]*domain.MaintenanceWindow, 0, len(byID))
	for _, w := range byID {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Update updates a maintenance window after validating timezone.
func (s *MaintenanceService) Update(ctx context.Context, mw *domain.MaintenanceWindow) error {
	if err := s.validateWindow(mw); err != nil {
		return err
	}
	return s.repo.Update(ctx, mw)
}

// Delete deletes a maintenance window by its ID.
func (s *MaintenanceService) Delete(ctx context.Context, id int64) error {
	return s.repo.Delete(ctx, id)
}

// ListMonitorIDs returns the IDs of the monitors covered by a maintenance window.
func (s *MaintenanceService) ListMonitorIDs(ctx context.Context, maintenanceID int64) ([]int64, error) {
	return s.linkRepo.ListByMaintenance(ctx, maintenanceID)
}

// AssignMonitor puts a single monitor under a maintenance window.
func (s *MaintenanceService) AssignMonitor(ctx context.Context, maintenanceID, monitorID int64) error {
	return s.linkRepo.Assign(ctx, maintenanceID, monitorID)
}

// UnassignMonitor removes a single monitor from a maintenance window.
func (s *MaintenanceService) UnassignMonitor(ctx context.Context, maintenanceID, monitorID int64) error {
	return s.linkRepo.Remove(ctx, maintenanceID, monitorID)
}

// SetMonitors makes the window's monitor set exactly monitorIDs, adding and
// removing links as needed. Callers must have already checked that the window
// and every monitor belong to the requesting user.
//
// A window with no monitors suppresses nothing — IsActive is per-monitor and
// only consults windows linked to that monitor.
func (s *MaintenanceService) SetMonitors(ctx context.Context, maintenanceID int64, monitorIDs []int64) error {
	current, err := s.linkRepo.ListByMaintenance(ctx, maintenanceID)
	if err != nil {
		return err
	}

	desired := make(map[int64]struct{}, len(monitorIDs))
	for _, id := range monitorIDs {
		desired[id] = struct{}{}
	}
	existing := make(map[int64]struct{}, len(current))
	for _, id := range current {
		existing[id] = struct{}{}
	}

	for id := range desired {
		if _, ok := existing[id]; !ok {
			if err := s.linkRepo.Assign(ctx, maintenanceID, id); err != nil {
				return err
			}
		}
	}
	for id := range existing {
		if _, ok := desired[id]; !ok {
			if err := s.linkRepo.Remove(ctx, maintenanceID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// NotifyRescheduled announces an edited window only when its schedule changed or
// it was switched on. Any other edit is of no interest to subscribers.
func (s *MaintenanceService) NotifyRescheduled(ctx context.Context, before, after *domain.MaintenanceWindow, monitorIDs []int64) {
	if before == nil || after == nil || (before.Active && sameSchedule(before, after)) {
		return
	}
	s.NotifyScheduled(ctx, after, monitorIDs)
}

// sameSchedule compares what the strategy of a window uses. Dates are compared
// in whole seconds, the precision that is stored.
func sameSchedule(a, b *domain.MaintenanceWindow) bool {
	if (a.Strategy == "cron") != (b.Strategy == "cron") {
		return false
	}
	if a.Strategy == "cron" {
		return strings.TrimSpace(a.CronExpr) == strings.TrimSpace(b.CronExpr) && a.Duration == b.Duration &&
			locationForTimezone(a.Timezone).String() == locationForTimezone(b.Timezone).String()
	}
	return a.StartDate.Unix() == b.StartDate.Unix() && a.EndDate.Unix() == b.EndDate.Unix()
}

// NotifyScheduled invokes the optional announcement notifier for an active
// window, once monitor links are committed. Delivery failures are logged
// and never fail the CRUD path (handoff §3.6 / §3.7).
func (s *MaintenanceService) NotifyScheduled(ctx context.Context, window *domain.MaintenanceWindow, monitorIDs []int64) {
	if s.announce == nil || window == nil || !window.Active {
		return
	}
	// Zero-monitor windows suppress and email nothing.
	if len(monitorIDs) == 0 {
		return
	}
	if err := s.announce.NotifyMaintenanceScheduled(ctx, window, monitorIDs); err != nil {
		slog.Error("maintenance: announcement notify failed",
			"maintenance_id", window.ID, "error", err)
	}
}

// IsActive checks if any maintenance window for the monitor is currently active.
// For 'single': half-open [StartDate, EndDate) in absolute UTC.
// For 'cron': uses the CronEvaluator port in the window's IANA timezone
// (empty timezone → UTC).
func (s *MaintenanceService) IsActive(ctx context.Context, monitorID int64) (bool, error) {
	windows, err := s.linkRepo.ListByMonitor(ctx, monitorID)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	for _, mw := range windows {
		if mw.Active && s.windowActiveAt(mw, now) {
			return true, nil
		}
	}
	return false, nil
}

func (s *MaintenanceService) windowActiveAt(mw *domain.MaintenanceWindow, now time.Time) bool {
	switch mw.Strategy {
	case "single":
		return !now.Before(mw.StartDate.UTC()) && now.Before(mw.EndDate.UTC())
	case "cron":
		return mw.CronExpr != "" && s.cronEval != nil && s.cronEval.IsWindowActive(mw.CronExpr, mw.Duration, now, locationForTimezone(mw.Timezone))
	default:
		return false
	}
}

// locationForTimezone loads an IANA location; empty or invalid → UTC.
// Invalid zones are rejected at create/update, so a bad stored value here is a
// data anomaly and must not panic the hot path.
func locationForTimezone(tz string) *time.Location {
	if tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}
