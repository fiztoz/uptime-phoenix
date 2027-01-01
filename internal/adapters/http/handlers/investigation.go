package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// CompareMonitors compares two or three explicitly selected visible monitors.
func CompareMonitors(svc *services.InvestigationService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, ok := userIDFromContext(c)
		if !ok {
			return unauthenticated(c)
		}
		var req struct {
			MonitorIDs []int64 `json:"monitor_ids"`
			From       string  `json:"from"`
			To         string  `json:"to"`
		}
		if err := c.Bind(&req); err != nil {
			return badRequest(c, "invalid_argument")
		}
		out, err := svc.Compare(c.Request().Context(), userID, req.MonitorIDs, req.From, req.To, time.Now())
		return investigationResult(c, out, err)
	}
}

func monitorWindow(c echo.Context, allowCursor bool) (int64, int64, string, string, error) {
	userID, ok := userIDFromContext(c)
	if !ok {
		_ = unauthenticated(c)
		return 0, 0, "", "", errAccessDenied
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id < 1 {
		_ = badRequest(c, "invalid_argument")
		return 0, 0, "", "", errAccessDenied
	}
	q, err := url.ParseQuery(c.Request().URL.RawQuery)
	if err != nil {
		_ = badRequest(c, "invalid_argument")
		return 0, 0, "", "", errAccessDenied
	}
	for name, values := range q {
		isCursor := allowCursor && (name == "before_time" || name == "before_id")
		if (name != "from" && name != "to" && !isCursor) || len(values) != 1 || values[0] == "" {
			_ = badRequest(c, "invalid_argument")
			return 0, 0, "", "", errAccessDenied
		}
	}
	return userID, id, q.Get("from"), q.Get("to"), nil
}

func investigationCursor(c echo.Context) (string, int64, error) {
	q := c.QueryParams()
	before, idText := q.Get("before_time"), q.Get("before_id")
	if before == "" && idText == "" {
		return "", 0, nil
	}
	if before == "" || idText == "" || len(q["before_time"]) != 1 || len(q["before_id"]) != 1 {
		_ = badRequest(c, "invalid_argument")
		return "", 0, errAccessDenied
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		_ = badRequest(c, "invalid_argument")
		return "", 0, errAccessDenied
	}
	return before, id, nil
}

// HealthChanges serves visible monitor changes since a required UTC instant.
func HealthChanges(access *services.AccessService, svc *services.InvestigationService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, ok := userIDFromContext(c)
		if !ok {
			return unauthenticated(c)
		}
		out, err := svc.Changes(c.Request().Context(), access, userID, c.QueryParam("since"), time.Now())
		return investigationResult(c, out, err)
	}
}

func investigationResult(c echo.Context, result any, err error) error {
	switch {
	case errors.Is(err, domain.ErrValidation):
		return badRequest(c, "invalid_argument")
	case errors.Is(err, ports.ErrNotFound):
		return c.JSON(http.StatusNotFound, errorBody("not_found"))
	case err != nil:
		return c.JSON(http.StatusServiceUnavailable, errorBody("source_unavailable"))
	default:
		return c.JSON(http.StatusOK, result)
	}
}

// HealthSummary serves the caller's current visible fleet counts.
func HealthSummary(svc *services.HealthSummaryService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, ok := userIDFromContext(c)
		if !ok {
			return unauthenticated(c)
		}
		if c.Request().URL.RawQuery != "" {
			return badRequest(c, "invalid_argument")
		}
		out, err := svc.Summarize(c.Request().Context(), userID, time.Now())
		if err != nil {
			return c.JSON(http.StatusServiceUnavailable, errorBody("source_unavailable"))
		}
		return c.JSON(http.StatusOK, out)
	}
}

// MonitorRegions serves current, redacted evidence only to explicitly enrolled keys.
func MonitorRegions(svc *services.MonitorRegionsService, recheck func(context.Context) bool) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		key, ok := c.Get(ContextAPIKeyKey).(domain.APIKeyPrincipal)
		if !ok || !domain.APIKeyHasScope(key.Scopes, domain.RegionalReadScope) {
			return c.JSON(http.StatusForbidden, errorBody("permission_denied"))
		}
		if c.Request().URL.RawQuery != "" {
			return badRequest(c, "invalid_argument")
		}
		userID, ok := userIDFromContext(c)
		if !ok {
			return unauthenticated(c)
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id < 1 {
			return badRequest(c, "invalid_argument")
		}
		ctx := c.Request().Context()
		out, err := svc.Current(ctx, userID, id, time.Now())
		if !recheck(ctx) {
			return c.JSON(http.StatusForbidden, errorBody("permission_denied"))
		}
		return investigationResult(c, out, err)
	}
}

// MonitorTimeline serves bounded lifecycle events for one visible monitor.
func MonitorTimeline(svc *services.InvestigationService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, id, from, to, err := monitorWindow(c, false)
		if err != nil {
			return err
		}
		out, err := svc.Timeline(c.Request().Context(), userID, id, from, to, time.Now())
		return investigationResult(c, out, err)
	}
}

// Availability serves the uptime of one visible monitor.
func Availability(svc *services.InvestigationService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, ok := userIDFromContext(c)
		if !ok {
			return unauthenticated(c)
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id < 1 {
			return badRequest(c, "invalid_argument")
		}
		out, err := svc.Availability(c.Request().Context(), userID, id, time.Now())
		return investigationResult(c, out, err)
	}
}

// RelatedFailures lists visible monitors with overlapping down evidence.
func RelatedFailures(access *services.AccessService, svc *services.InvestigationService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, id, from, to, err := monitorWindow(c, false)
		if err != nil {
			return err
		}
		out, err := svc.Related(c.Request().Context(), access, userID, id, from, to, time.Now())
		return investigationResult(c, out, err)
	}
}

// InvestigateMonitor serves a single authenticated, read-only evidence window.
func InvestigateMonitor(svc *services.InvestigationService) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		userID, id, from, to, err := monitorWindow(c, true)
		if err != nil {
			return err
		}
		before, beforeID, err := investigationCursor(c)
		if err != nil {
			return err
		}
		var result *services.Investigation
		if before != "" {
			result, err = svc.InvestigateBefore(c.Request().Context(), userID, id, from, to, before, beforeID, time.Now())
		} else {
			result, err = svc.Investigate(c.Request().Context(), userID, id, from, to, time.Now())
		}
		return investigationResult(c, result, err)
	}
}
