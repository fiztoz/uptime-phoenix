package domain

import "time"

// User represents an authenticated user of the system.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	Active       bool
	// IsAdmin grants access to admin-only endpoints (user management). The
	// first user created via the bootstrap Register flow is always an
	// admin; every other user defaults to false unless explicitly created
	// or promoted by an existing admin.
	IsAdmin bool
	// CanManageNotifications lets a non-admin create/update/delete notifications
	// and attach/detach them to monitors they can view. Admins always may,
	// regardless of this flag.
	CanManageNotifications bool
	// CanManageMaintenance lets a non-admin create/update/delete maintenance
	// windows and assign/unassign monitors they can view. Admins always may,
	// regardless of this flag.
	CanManageMaintenance bool
	// CanViewExtensions lets a non-admin discover and launch operator-registered
	// extension pages through Phoenix. Admins always may, regardless of this flag.
	// The extension's direct Ingress path must enforce its own authorization.
	CanViewExtensions bool
	// CanCreateAPIKeys permits self-service API keys for the current owner.
	CanCreateAPIKeys bool
	// CanViewAllMonitors is the read-only variant of admin visibility: the user
	// sees every monitor and group in the install, including ones created after
	// the flag was set. It never implies write — CanEditMonitor / CanEditGroup
	// still require admin or ownership. Admins always may, regardless of this flag.
	CanViewAllMonitors bool
	// CanCreateMonitors lets a non-admin create monitors inside groups covered
	// by one of their group grants. The creator is recorded in Monitor.UserID
	// and may then edit, clone and delete that monitor — and only that monitor.
	// The flag confers no power over monitors somebody else created, however
	// visible they are to this user: being able to make monitors is not being
	// able to touch other people's.
	CanCreateMonitors bool
	// CanCreateTopLevelMonitors lets a non-admin who also holds CanCreateMonitors
	// place new monitors outside any group (group_id null). Without this flag,
	// non-admin creates are limited to granted groups. Admins always may.
	// Independent of grants: it does not expand which groups the user can see.
	CanCreateTopLevelMonitors bool
	// CanCreateGroups lets a non-admin create monitor groups (folders), with
	// the same owner-scoped follow-on rights as CanCreateMonitors — see
	// MonitorGroup.UserID.
	CanCreateGroups bool
	// CanEditGroupMetadata lets a non-admin edit metadata on groups they can
	// VIEW (description, owner/contact, condition, threshold, weight, collapsed).
	// It does NOT allow renaming, re-parenting, or deleting a group — those stay
	// admin/creator-only via CanEditGroup. Independent of CanCreateGroups.
	CanEditGroupMetadata bool
	Timezone             string
	TOTPSecret           string
	TOTPEnabled          bool
	// TOTPGeneration identifies the stored TOTP credential. Every secret
	// replacement or removal starts a new generation, so a code verified
	// against a stale snapshot can never be consumed for a newer secret.
	// It is read-only outside UserRepository's TOTP methods and is never
	// exposed through user views or exports.
	TOTPGeneration int64
	// PrivilegeRevision changes whenever Active, IsAdmin or any capability flag
	// changes, so a demotion followed by re-promotion still differs. Storage
	// owns it: user updates never write it directly. Changing it ends the
	// user's automation enrollments and pending plans (see SamePrivileges).
	PrivilegeRevision int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// SamePrivileges reports whether a and b carry the same role and capability
// flags. Any difference bumps User.PrivilegeRevision on update.
func SamePrivileges(a, b *User) bool {
	return a.Active == b.Active && a.IsAdmin == b.IsAdmin &&
		a.CanManageNotifications == b.CanManageNotifications &&
		a.CanManageMaintenance == b.CanManageMaintenance &&
		a.CanViewExtensions == b.CanViewExtensions &&
		a.CanCreateAPIKeys == b.CanCreateAPIKeys &&
		a.CanViewAllMonitors == b.CanViewAllMonitors &&
		a.CanCreateMonitors == b.CanCreateMonitors &&
		a.CanCreateTopLevelMonitors == b.CanCreateTopLevelMonitors &&
		a.CanCreateGroups == b.CanCreateGroups &&
		a.CanEditGroupMetadata == b.CanEditGroupMetadata
}
