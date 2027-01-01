package repository

import (
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

// UserModel maps the users table.
type UserModel struct {
	bun.BaseModel `bun:"table:users"`

	ID                        int64  `bun:"id,pk,autoincrement"`
	Username                  string `bun:"username,notnull"`
	AuthHash                  string `bun:"password_hash,notnull"` // bcrypt hash from auth adapter
	Active                    bool   `bun:"active,notnull"`        // No bun default: a zero value would become DEFAULT (true).
	IsAdmin                   bool   `bun:"is_admin,notnull,default:false"`
	CanManageNotifications    bool   `bun:"can_manage_notifications,notnull,default:false"`
	CanManageMaintenance      bool   `bun:"can_manage_maintenance,notnull,default:false"`
	CanCreateAPIKeys          bool   `bun:"can_create_api_keys,notnull,default:false"`
	CanViewExtensions         bool   `bun:"can_view_extensions,notnull,default:false"`
	CanViewAllMonitors        bool   `bun:"can_view_all_monitors,notnull,default:false"`
	CanCreateMonitors         bool   `bun:"can_create_monitors,notnull,default:false"`
	CanCreateTopLevelMonitors bool   `bun:"can_create_top_level_monitors,notnull,default:false"`
	CanCreateGroups           bool   `bun:"can_create_groups,notnull,default:false"`
	CanEditGroupMetadata      bool   `bun:"can_edit_group_metadata,notnull,default:false"`
	Timezone                  string `bun:"timezone,default:'UTC'"`
	TOTPSeed                  string `bun:"totp_secret"` // encrypted TOTP seed
	TOTPOn                    bool   `bun:"totp_enabled,notnull,default:false"`
	// TOTPGeneration is read for replay fencing. UserModelFromDomain never
	// sets it (inserts take the column default) and Update excludes it, so
	// only the TOTP statements in user_totp.go change it (migration 090).
	TOTPGeneration int64 `bun:"totp_generation,notnull,default:0"`
	// PrivilegeRevision is read-only here like TOTPGeneration: inserts take
	// the column default and Update excludes it. UpdateUserWithAccess bumps
	// it when a role or capability flag changes (migration 107/108).
	PrivilegeRevision int64     `bun:"privilege_revision,notnull,default:0"`
	CreatedAt         time.Time `bun:"created_at,notnull"`
	UpdatedAt         time.Time `bun:"updated_at,notnull"`
}

// ToDomain converts a UserModel to a domain.User.
func (m *UserModel) ToDomain() *domain.User {
	return &domain.User{
		ID:                        m.ID,
		Username:                  m.Username,
		PasswordHash:              m.AuthHash,
		Active:                    m.Active,
		IsAdmin:                   m.IsAdmin,
		CanManageNotifications:    m.CanManageNotifications,
		CanManageMaintenance:      m.CanManageMaintenance,
		CanCreateAPIKeys:          m.CanCreateAPIKeys,
		CanViewExtensions:         m.CanViewExtensions,
		CanViewAllMonitors:        m.CanViewAllMonitors,
		CanCreateMonitors:         m.CanCreateMonitors,
		CanCreateTopLevelMonitors: m.CanCreateTopLevelMonitors,
		CanCreateGroups:           m.CanCreateGroups,
		CanEditGroupMetadata:      m.CanEditGroupMetadata,
		Timezone:                  m.Timezone,
		TOTPSecret:                m.TOTPSeed,
		TOTPEnabled:               m.TOTPOn,
		TOTPGeneration:            m.TOTPGeneration,
		PrivilegeRevision:         m.PrivilegeRevision,
		CreatedAt:                 m.CreatedAt,
		UpdatedAt:                 m.UpdatedAt,
	}
}

// UserModelFromDomain converts a domain.User to a UserModel.
func UserModelFromDomain(u *domain.User) *UserModel {
	return &UserModel{
		ID:                        u.ID,
		Username:                  u.Username,
		AuthHash:                  u.PasswordHash,
		Active:                    u.Active,
		IsAdmin:                   u.IsAdmin,
		CanManageNotifications:    u.CanManageNotifications,
		CanManageMaintenance:      u.CanManageMaintenance,
		CanCreateAPIKeys:          u.CanCreateAPIKeys,
		CanViewExtensions:         u.CanViewExtensions,
		CanViewAllMonitors:        u.CanViewAllMonitors,
		CanCreateMonitors:         u.CanCreateMonitors,
		CanCreateTopLevelMonitors: u.CanCreateTopLevelMonitors,
		CanCreateGroups:           u.CanCreateGroups,
		CanEditGroupMetadata:      u.CanEditGroupMetadata,
		Timezone:                  u.Timezone,
		TOTPSeed:                  u.TOTPSecret,
		TOTPOn:                    u.TOTPEnabled,
		CreatedAt:                 u.CreatedAt,
		UpdatedAt:                 u.UpdatedAt,
	}
}
