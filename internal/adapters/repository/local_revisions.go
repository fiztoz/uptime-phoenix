package repository

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// localRevisions remembers what applied revisions say about the channels or the monitors,
// by their ID. An applied revision never changes, so each one is authenticated and opened
// only once. Otherwise every alert that was queued before some saves would open all
// revisions since then, and all settings stay locked meanwhile.
type localRevisions[V any] struct {
	opening       sync.Mutex
	mu            sync.Mutex
	recent, older map[localConfigVersion]map[int64]V
	values        int // In recent, plus one for each revision.
}

// localConfigVersion names an authenticated document of the hub's own probe.
type localConfigVersion struct {
	revision      int64
	hubID, sha256 string
}

// open returns the values that read finds in a revision. It keeps at most limit values.
func (r *localRevisions[V]) open(ctx context.Context, db bun.IDB, protector ports.ProbeConfigProtector, version localConfigVersion, limit int, read func([]byte, domain.ProbeConfigTarget) (map[int64]V, error)) (map[int64]V, error) {
	if values, known := r.recall(version, limit); known {
		return values, nil
	}
	var snapshot probeConfigModel
	if err := db.NewSelect().Model(&snapshot).Where("probe_id = ? AND revision = ?", domain.LocalProbeID, version.revision).Scan(ctx); err != nil {
		return nil, err
	}
	// Right after a save, many results need the new revision. Opening it takes time and a
	// lot of memory, so only the first one does that. This lock is not held for a query.
	r.opening.Lock()
	defer r.opening.Unlock()
	if values, known := r.recall(version, limit); known {
		return values, nil
	}
	metadata := snapshot.domain().ProbeConfigMetadata
	plain, err := protector.Open(ctx, metadata, snapshot.ProtectedPayload)
	if err != nil {
		return nil, domain.ErrInternal
	}
	defer clear(plain)
	if metadata.HubID != version.hubID || fmt.Sprintf("%x", sha256.Sum256(plain)) != version.sha256 {
		return nil, domain.ErrInternal
	}
	values, err := read(plain, metadata.ProbeConfigTarget)
	if err != nil {
		return nil, domain.ErrInternal
	}
	r.remember(version, values, limit)
	return values, nil
}

func (r *localRevisions[V]) recall(version localConfigVersion, limit int) (map[int64]V, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	values, known := r.recent[version]
	if !known {
		if values, known = r.older[version]; known {
			delete(r.older, version)
			r.keep(version, values, limit)
		}
	}
	return values, known
}

func (r *localRevisions[V]) remember(version localConfigVersion, values map[int64]V, limit int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.recent[version]; !known {
		r.keep(version, values, limit)
	}
}

// keep starts a new half when one is full. That drops the revisions which nobody used
// since the last time.
func (r *localRevisions[V]) keep(version localConfigVersion, values map[int64]V, limit int) {
	if r.recent == nil || r.values+len(values) >= limit/2 {
		r.recent, r.older, r.values = make(map[localConfigVersion]map[int64]V), r.recent, 0
	}
	r.recent[version] = values
	r.values += len(values) + 1
}
