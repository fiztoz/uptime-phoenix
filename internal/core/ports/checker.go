package ports

import (
	"context"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// CheckResult holds the outcome of a single monitor check.
type CheckResult struct {
	Status     domain.Status
	LatencyMs  int64 // primary probe latency only
	DurationMs int64 // total checker duration, including auxiliary observations
	Message    string
	// Failure is the categorical reason behind a DOWN result, for places that
	// must not store Message. Zero when the checker cannot name one.
	Failure    domain.CheckFailure
	Metadata   map[string]string // e.g. {"tls_days_remaining": "45"}
	Conditions []domain.ConditionObservation
	// RateLimit is set when a failed check shows that the target is limiting
	// requests. It only paces the next check and is never persisted.
	RateLimit *RateLimit

	// Multi-region execution context (captured at schedule time).
	ConfigRevision       int64
	AssignmentGeneration int64
	// LeaseFence pins this result to the worker lease instance that authorized
	// the check (captured at queue time by the sharded scheduler). Nil for
	// ordinary local and push recording, which carry no worker authority.
	LeaseFence *domain.LeaseFence
}

// RateLimit is a target's request to be checked less often.
type RateLimit struct {
	// RetryAfter is the wait the target asked for, or zero when it named none.
	RetryAfter time.Duration
}

// Checker defines the interface that every monitor type must implement.
type Checker interface {
	Type() string
	Validate(config map[string]any) error
	Check(ctx context.Context, config map[string]any) (CheckResult, error)
}

// MonitorConfigValidator checks a monitor config with the checker for its
// type, as every way of creating or changing a monitor does. Plans prepared
// by enrolled MCP keys use it too, on top of their own stricter allowlist.
type MonitorConfigValidator func(monitorType string, config map[string]any) error
