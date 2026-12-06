package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type extensionGrantView struct {
	ExtensionID string                `json:"extension_id"`
	Level       domain.ExtensionLevel `json:"level"`
	GrantedBy   int64                 `json:"granted_by"`
	GrantedAt   time.Time             `json:"granted_at"`
}

type extensionAccessView struct {
	Grants []extensionGrantView `json:"grants"`
}

func extensionAccessError(c echo.Context, err error) error {
	if errors.Is(err, ports.ErrNotFound) {
		return c.JSON(http.StatusNotFound, errorBody("user not found"))
	}
	return mapAuthError(c, err)
}

// GetExtensionAccess lists an account's explicit grants, including undeployed entries.
func (h *UserHandlers) GetExtensionAccess(c echo.Context) error {
	actor, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return badRequest(c, "invalid user id")
	}
	if h.access == nil {
		return c.JSON(http.StatusForbidden, errorBody("access control unavailable"))
	}
	grants, err := h.access.ListExtensionAccess(c.Request().Context(), actor, id)
	if err != nil {
		return extensionAccessError(c, err)
	}
	view := extensionAccessView{Grants: make([]extensionGrantView, 0, len(grants))}
	for _, g := range grants {
		view.Grants = append(view.Grants, extensionGrantView{ExtensionID: g.ExtensionID, Level: g.Level, GrantedBy: g.GrantedBy, GrantedAt: g.GrantedAt.UTC()})
	}
	return c.JSON(http.StatusOK, view)
}

// ReplaceExtensionAccess atomically replaces all grants. Removing every grant requires an explicit empty array.
func (h *UserHandlers) ReplaceExtensionAccess(c echo.Context) error {
	actor, ok := userIDFromContext(c)
	if !ok {
		return unauthenticated(c)
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return badRequest(c, "invalid user id")
	}
	if h.access == nil {
		return c.JSON(http.StatusForbidden, errorBody("access control unavailable"))
	}
	var req struct {
		Grants *[]struct {
			ExtensionID string                `json:"extension_id"`
			Level       domain.ExtensionLevel `json:"level"`
		} `json:"grants"`
	}
	if err := c.Bind(&req); err != nil || req.Grants == nil {
		return badRequest(c, "grants must be an array")
	}
	grants := make([]domain.ExtensionGrant, 0, len(*req.Grants))
	for _, g := range *req.Grants {
		grants = append(grants, domain.ExtensionGrant{ExtensionID: g.ExtensionID, Level: g.Level})
	}
	if err := h.access.ReplaceExtensionAccess(c.Request().Context(), actor, id, grants); err != nil {
		return extensionAccessError(c, err)
	}
	return h.GetExtensionAccess(c)
}
