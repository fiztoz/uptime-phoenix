package domain

import "time"

// Alert lifecycle statuses. An alert opens on confirmed DOWN, may be
// acknowledged while still open, and resolves on recovery (or never — a
// monitor can stay DOWN forever with a firing/acked alert).
const (
	AlertStatusFiring   = "firing"
	AlertStatusAcked    = "acked"
	AlertStatusResolved = "resolved"

	// AlertAckTokenLifetime bounds unauthenticated acknowledgement links. A
	// later escalation can rotate the token and start a fresh window.
	AlertAckTokenLifetime = 24 * time.Hour
)

// Alert is an assignment-level outage record with an acknowledgement lifecycle.
//
// One open alert (firing or acked) exists per monitor/probe/assignment generation at a time. That uniqueness
// is enforced by OpenMonitorID (set to MonitorID while open, NULL when resolved)
// with a composite UNIQUE constraint — MariaDB/SQLite both allow multiple NULL values in a
// unique key, so resolved rows never block the next outage.
//
// AckToken is a high-entropy secret used by the unauthenticated deep-link ack
// path. It is never returned on list endpoints; only the authenticated Get and
// the deep-link flow consume it.
type Alert struct {
	// SourceAlertID is the immutable UUID used by regional incident/delivery records.
	// ID and AckToken retain their existing local API and acknowledgement meanings.
	SourceAlertID string
	// TransitionVersion advances only when a lifecycle transition is persisted.
	TransitionVersion    int64
	ProbeID              string
	AssignmentGeneration int64
	ID                   int64
	MonitorID            int64
	Status               string // firing | acked | resolved
	Message              string
	FiredAt              time.Time
	AckedAt              *time.Time
	AckedByUserID        *int64
	ResolvedAt           *time.Time
	AckToken             string
	AckTokenExpiresAt    time.Time
	// OpenMonitorID is MonitorID while the alert is open (firing/acked) and nil
	// once resolved. See the uniqueness note above.
	OpenMonitorID *int64
	// InitialNotifiedAt is when the step-zero DOWN notification was attempted
	// on the legacy in-process path. Nil on an open alert means that no channel
	// was active, or that the process stopped between opening the alert and calling
	// the providers. The next DOWN check with an active channel sends it
	// (at-least-once). Durable outbox delivery does not use it, and sets it when a
	// channel has accepted the alert.
	InitialNotifiedAt *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// IsOpen reports whether the alert still represents an ongoing outage.
func (a *Alert) IsOpen() bool {
	if a == nil {
		return false
	}
	return a.Status == AlertStatusFiring || a.Status == AlertStatusAcked
}

// IsAcked reports whether the open alert has been acknowledged.
func (a *Alert) IsAcked() bool {
	return a != nil && a.Status == AlertStatusAcked
}
