package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// RegionalCommitRepository atomically records one local/edge evaluation.
// Implementations must persist observation and regional state together.
// Incident is optional; delivery intents require its matching transition and
// are committed in the same transaction. The method performs no provider I/O and does not
// advance a remote ingest cursor.
type RegionalCommitRepository interface {
	Commit(ctx context.Context, commit domain.RegionalCommit) error
	GetState(ctx context.Context, monitorID int64, probeID string) (*domain.RegionalState, error)
	// ListStates returns current evidence for one monitor, ordered by probe_id.
	// Missing monitors yield an empty slice, not rows from other monitors.
	ListStates(ctx context.Context, monitorID int64) ([]domain.RegionalState, error)
	// ListObservations returns ordered regional history in [from, to].
	// Implementations must force from/to to UTC at the database boundary.
	ListObservations(ctx context.Context, monitorID int64, probeID string, from, to time.Time) ([]domain.RegionalObservation, error)
	// ListObservationsInRange returns every probe's ordered history in [from, to].
	ListObservationsInRange(ctx context.Context, monitorID int64, from, to time.Time) ([]domain.RegionalObservation, error)
}

// MonitorHealthProjectionRepository stores overall snapshots, history, and dirty work.
// Regional reads stay on RegionalCommitRepository; overall reads use these rows or
// ReconstructOverallHistory. Implementations force UTC at the database boundary.
type MonitorHealthProjectionRepository interface {
	PutHealthState(ctx context.Context, state *domain.MonitorHealthState) error
	GetHealthState(ctx context.Context, monitorID int64) (*domain.MonitorHealthState, error)
	// ListProjectionVersions returns the stored version for each monitor that has
	// one. Missing monitors are absent. The read is one batched query per chunk.
	ListProjectionVersions(ctx context.Context, monitorIDs []int64) (map[int64]int64, error)
	ReplaceHealthHistory(ctx context.Context, monitorID int64, from, to time.Time, intervals []domain.MonitorHealthInterval) error
	ListHealthHistory(ctx context.Context, monitorID int64, from, to time.Time) ([]domain.MonitorHealthInterval, error)
	// ListHealthHistoryForMonitors returns the overall status of many monitors
	// in one batched read. Intervals carry only From, To and Status, and touching
	// ones with the same status are one. Bounds are not clipped; callers clip.
	ListHealthHistoryForMonitors(ctx context.Context, monitorIDs []int64, from, to time.Time) (map[int64][]domain.MonitorHealthInterval, error)
	MarkDirty(ctx context.Context, buckets []domain.DirtyBucket) error
	ListDirty(ctx context.Context, resolution string, limit int) ([]domain.DirtyBucket, error)
	ClearDirty(ctx context.Context, buckets []domain.DirtyBucket) error
}

// OverallStatusReader returns the stored overall status of the given monitors
// that are checked from a remote region. All others are absent: their own latest
// check is their status. It is one batched query per chunk.
type OverallStatusReader interface {
	OverallStatuses(ctx context.Context, monitorIDs []int64) (map[int64]domain.Status, error)
}

// ProbeIngestRepository atomically accepts a contiguous remote telemetry prefix.
// Duplicate sequences at or below the committed cursor are no-ops. Undeclared
// gaps and identity mismatches return ErrConflict. GetCursor never invents a stream.
type ProbeIngestRepository interface {
	Ingest(ctx context.Context, batch domain.ProbeIngestBatch) (committedSeq int64, err error)
	GetCursor(ctx context.Context, probeID, streamID string) (committedSeq int64, err error)
}

// ProbeIncidentRepository stores source-owned regional incidents. Hub mirror IDs
// are assigned on insert and are distinct from source_alert_id. Put is idempotent
// at the same transition version and rejects lower versions or identity changes.
// Aggregate/group incidents are not accepted. The method performs no provider I/O.
type ProbeIncidentRepository interface {
	PutIncident(ctx context.Context, incident *domain.RegionalIncident) error
	GetIncident(ctx context.Context, sourceAlertID string) (*domain.RegionalIncident, error)
	// ListIncidentsByMonitor leaves out incidents an administrator removed.
	ListIncidentsByMonitor(ctx context.Context, monitorID int64) ([]domain.RegionalIncident, error)
}

// RegionalIncidentLog is the list of remote incidents people see for one monitor.
type RegionalIncidentLog interface {
	// RecentIncidents returns every open incident and the newest resolved ones up
	// to limit, open first and newest first, and how many resolved ones there are.
	RecentIncidents(ctx context.Context, monitorID int64, limit int) ([]domain.RegionalIncidentRecord, int, error)
	// DismissIncident removes one resolved incident from the list. An open one
	// returns ErrConflict. Doing it again changes nothing.
	DismissIncident(ctx context.Context, monitorID int64, sourceAlertID string, at time.Time) error
	// DismissResolved removes all resolved incidents and reports how many.
	DismissResolved(ctx context.Context, monitorID int64, at time.Time) (int64, error)
}

// ProbeDeliveryRepository stores source delivery outcomes. PutDelivery correlates
// an already persisted incident transition and may advance attempt without changing
// delivery identity. It never sends a notification.
type ProbeDeliveryRepository interface {
	PutDelivery(ctx context.Context, delivery *domain.RegionalDelivery) error
	GetDelivery(ctx context.Context, deliveryID string) (*domain.RegionalDelivery, error)
	ListDeliveriesByIncident(ctx context.Context, sourceAlertID string) ([]domain.RegionalDelivery, error)
}
