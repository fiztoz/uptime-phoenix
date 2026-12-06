package memory

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// ExtensionGrants lists a user's grants in catalog ID order.
func (r *UserRepo) ExtensionGrants(_ context.Context, userID int64) ([]domain.ExtensionGrant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]domain.ExtensionGrant, 0, len(r.extensions[userID]))
	for _, g := range r.extensions[userID] {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExtensionID < out[j].ExtensionID })
	return out, nil
}

func (r *UserRepo) syncLegacyExtension(id int64, enabled bool, at time.Time) {
	grants := r.extensions[id]
	if grants == nil {
		grants = make(map[string]domain.ExtensionGrant)
		r.extensions[id] = grants
	}
	g, exists := grants["*"]
	switch {
	case enabled && !exists:
		grants["*"] = domain.ExtensionGrant{ExtensionID: "*", Level: domain.ExtensionView, GrantedAt: at}
	case !enabled && g.Level == domain.ExtensionView:
		delete(grants, "*")
	}
}

// ReplaceExtensionGrants verifies current authority and replaces the entire set.
func (r *UserRepo) ReplaceExtensionGrants(_ context.Context, actorID, userID int64, next []domain.ExtensionGrant, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	actor := r.users[actorID]
	if actor == nil || !actor.IsAdmin || !actor.Active {
		return domain.ErrUnauthorized
	}
	target := r.users[userID]
	if target == nil {
		return ports.ErrNotFound
	}
	grants := make(map[string]domain.ExtensionGrant, len(next))
	old := r.extensions[userID]
	for _, g := range next {
		prev := old[g.ExtensionID]
		if prev.Level == g.Level {
			grants[g.ExtensionID] = prev
			continue
		}
		grants[g.ExtensionID] = domain.ExtensionGrant{ExtensionID: g.ExtensionID, Level: g.Level, GrantedBy: actorID, GrantedAt: at}
		slog.Info("extension grant changed", "user_id", userID, "extension_id", g.ExtensionID, "old_level", prev.Level, "new_level", g.Level, "granted_by", actorID)
	}
	for id, g := range old {
		if _, ok := grants[id]; !ok {
			slog.Info("extension grant changed", "user_id", userID, "extension_id", id, "old_level", g.Level, "new_level", "", "granted_by", actorID)
		}
	}
	r.extensions[userID] = grants
	target.CanViewExtensions = grants["*"].Level == domain.ExtensionView
	return nil
}
