// Package ports defines the interfaces that adapters must implement.
// No implementations, no external imports — only stdlib and domain types.
package ports

import (
	"errors"
	"fmt"
)

// Storage-level error sentinels.
//
// Adapters return these so service-layer code can use errors.Is to react
// to specific failure modes (e.g. translate ErrConflict into HTTP 409).
// Domain-level duplicates live in github.com/fiztoz/uptime-phoenix/internal/core/domain/errors.go
// — the two sets are distinct on purpose: domain.ErrXxx represents
// business semantics ("this user is not allowed to do that"), while
// ports.ErrXxx represents storage mechanics ("the row already exists").
var (
	// ErrNotFound is returned by repository lookups that miss.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned by repository writes that violate a
	// uniqueness constraint (e.g. duplicate username, slug, or domain).
	ErrConflict = errors.New("conflict")
	// ErrSettingsNotApplied is the ErrConflict between saving settings and applying
	// them, or with somebody who is changing them right now. That takes moments, so
	// the caller can try again.
	ErrSettingsNotApplied = fmt.Errorf("saved settings are not applied yet: %w", ErrConflict)
	// ErrSettingsChanged is the ErrConflict for a check result that no longer says
	// anything about its monitor: by now the monitor is checked in another way or not at
	// all. Nothing was stored. The monitor can be checked again at once.
	ErrSettingsChanged = fmt.Errorf("the monitor is checked with other settings now: %w", ErrConflict)
	// ErrStaleLocalState means another check committed after retry evaluation.
	// No part of the rejected check has been persisted.
	ErrStaleLocalState = errors.New("local regional state changed")
	// ErrStaleLease means the worker lease that authorized a queued check no
	// longer authorizes it: the lease expired, was released, or its instance
	// was replaced (including by the same worker reacquiring after expiry).
	// No part of the rejected check has been persisted. Callers must NOT retry:
	// unlike ErrStaleLocalState, re-evaluation cannot restore authority — the
	// work must be re-queued under current lease ownership.
	ErrStaleLease = errors.New("worker lease is stale")
	// ErrMonitorAlreadyLinked is a specific conflict returned when a
	// monitor is already assigned to a status page. This is more precise
	// than ErrConflict and produces a clearer user-facing message than
	// the generic "slug or custom domain already in use".
	ErrMonitorAlreadyLinked = errors.New("monitor already linked to status page")
)
