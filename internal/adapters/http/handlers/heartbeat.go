package handlers

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// HeartbeatHandlers exposes heartbeat query endpoints.
//
// Every route here is scoped to a single monitor, so every route gates on
// "can this caller VIEW that monitor?" via the access service. ClearHistory is
// additionally admin-only (destroying a monitor's history is a monitor mutation)
// and is wrapped in middleware.RequireAdmin by the router.
type HeartbeatHandlers struct {
	svc     *services.HeartbeatService
	access  *services.AccessService
	overall overallHistoryReader
}

// NewHeartbeatHandlers creates handlers for heartbeat queries.
func NewHeartbeatHandlers(svc *services.HeartbeatService, access *services.AccessService) *HeartbeatHandlers {
	return &HeartbeatHandlers{svc: svc, access: access}
}

// SetOverall binds the section-7.2 overall-history reader that switches the
// unqualified endpoints to the policy-evaluated timeline for multi-probe
// monitors. A local-only monitor keeps today's measured rows either way.
func (h *HeartbeatHandlers) SetOverall(overall overallHistoryReader) {
	if h != nil {
		h.overall = overall
	}
}

type heartbeatView struct {
	ID        int64  `json:"id"`
	MonitorID int64  `json:"monitor_id"`
	Status    string `json:"status"`
	Ping      int    `json:"ping"`
	Message   string `json:"message"`
	Time      string `json:"time"`
	Important bool   `json:"important"`
	// Scope and latency_available are the section-7.2 compatibility markers:
	// overall rows are policy-evaluated segments with the unmeasured zero ping,
	// and only local/regional rows carry measured latency.
	Scope            string `json:"scope"`
	LatencyAvailable bool   `json:"latency_available"`
	// FailingRegions explains an overall DOWN row. Other rows omit it.
	FailingRegions []failingRegionView `json:"failing_regions,omitempty"`
}

type failingRegionView struct {
	ProbeID string `json:"probe_id"`
	Name    string `json:"name"`
	Message string `json:"message"`
}

type chartBucketView struct {
	Time string  `json:"time"`
	Min  int     `json:"min"`
	Avg  float64 `json:"avg"`
	Max  int     `json:"max"`
}

type downtimeIntervalView struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type chartDataView struct {
	Coverage          *chartCoverageView     `json:"coverage,omitempty"`
	Buckets           []chartBucketView      `json:"buckets"`
	DowntimeIntervals []downtimeIntervalView `json:"downtime_intervals"`
	UnknownIntervals  []downtimeIntervalView `json:"unknown_intervals"`
	Scope             string                 `json:"scope"`
	LatencyAvailable  bool                   `json:"latency_available"`
}

// overallHistoryReader is the optional section-7.2 surface that decides which
// stream the unqualified endpoints serve. Without it the endpoints keep
// today's local measured behavior exactly.
type overallHistoryReader interface {
	AbsoluteOverallChart(context.Context, int64, int64, time.Time, time.Time, int) (*services.ChartData, error)
	OverallHistory(context.Context, int64, int64, time.Time, time.Time) (*services.OverallHistoryResult, error)
	OverallStatusHistory(ctx context.Context, userID, monitorID int64, from, to time.Time, limit int) (*services.OverallHistoryResult, error)
}

// ListByMonitor handles GET /api/monitors/:id/heartbeats.
func (h *HeartbeatHandlers) ListByMonitor(c echo.Context) error {
	monitorID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}

	hours := parseHeartbeatHours(c)
	limit := parseHeartbeatLimit(c)
	order := parseHeartbeatOrder(c)
	importantOnly := parseImportantOnly(c)

	// UTC, not local: heartbeats are stored as UTC wall-clock, and a local-zoned
	// bound is rendered as its local wall-clock in the SQL, shifting the window by
	// the server's UTC offset. See heartbeatWindow.
	from, to := heartbeatWindow(hours)
	ctx := c.Request().Context()
	if h.overall != nil {
		if userID, ok := userIDFromContext(c); ok {
			var result *services.OverallHistoryResult
			if importantOnly != nil && *importantOnly {
				// Important rows are the status changes, which need no raw
				// evidence for the time in between.
				result, err = h.overall.OverallStatusHistory(ctx, userID, monitorID, from, to, limit)
			} else {
				result, err = h.overall.OverallHistory(ctx, userID, monitorID, from, to)
			}
			if err != nil {
				return mapMonitorError(c, err)
			}
			if !result.LocalOnly {
				return c.JSON(http.StatusOK, toOverallHeartbeatViews(result.Rows, monitorID, limit, order, importantOnly))
			}
		}
	}
	var heartbeats []*domain.Heartbeat
	// The cap applies after filtering, so both reads filter and cap in the
	// database: a 30-day window holds tens of thousands of checks and only a few
	// status changes.
	if importantOnly != nil && *importantOnly {
		heartbeats, err = h.svc.ListRecentImportantByMonitor(ctx, monitorID, from, to, limit)
	} else {
		heartbeats, err = h.svc.ListRecentByMonitor(ctx, monitorID, from, to, limit)
	}
	if err != nil {
		return mapMonitorError(c, err)
	}

	filtered := filterHeartbeats(heartbeats, importantOnly)
	// Cap to the MOST RECENT `limit` rows before applying the requested order.
	// Sorting ascending first and then truncating returns the OLDEST rows in the
	// window instead: the "Recent Checks" bar asks for hours=24&limit=60&order=asc,
	// and on a monitor with more than 60 beats in 24h that served the first 60
	// checks of the day — a monitor that had been down for hours still rendered a
	// full row of green. Same desc-limit-then-reorder shape as GetChartData.
	recent := limitHeartbeats(sortHeartbeats(filtered, "desc"), limit)
	sorted := sortHeartbeats(recent, order)
	return c.JSON(http.StatusOK, toHeartbeatViews(sorted))
}

// GetChartData handles GET /api/monitors/:id/heartbeats/chart.
// Returns server-side bucketed latency and downtime intervals (Go chart_aggregate).
func (h *HeartbeatHandlers) GetChartData(c echo.Context) error {
	monitorID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}

	window, err := parseChartWindow(c)
	if err != nil {
		return badRequest(c, err.Error())
	}
	const chartIntervalMax = 1000
	ctx := c.Request().Context()
	if window.absolute {
		if userID, ok := userIDFromContext(c); ok && h.overall != nil {
			data, err := h.overall.AbsoluteOverallChart(ctx, userID, monitorID, window.from, window.to, chartIntervalMax)
			if err != nil {
				return mapMonitorError(c, err)
			}
			if data != nil {
				return c.JSON(http.StatusOK, measuredChartView(*data, "overall"))
			}
		}
		data, err := h.svc.AbsoluteChart(ctx, monitorID, window.from, window.to, window.width, chartIntervalMax)
		if err != nil {
			return mapMonitorError(c, err)
		}
		return c.JSON(http.StatusOK, measuredChartView(data, "local"))
	}
	from, to := window.from, window.to
	if h.overall != nil {
		if userID, ok := userIDFromContext(c); ok {
			result, err := h.overall.OverallStatusHistory(c.Request().Context(), userID, monitorID, from, to, 0)
			if err != nil {
				return mapMonitorError(c, err)
			}
			if !result.LocalOnly {
				return c.JSON(http.StatusOK, toOverallChartView(result.Intervals))
			}
		}
	}
	// The whole window is aggregated (in SQL on both engines), so the chart
	// covers every labeled hour. The old guard kept only the newest 2000 raw
	// beats — ~16.7 h of a 24 h range at 30 s (#195). The response is bounded
	// instead by one row per bucket (<= 721 at 720 h) and chartIntervalMax.
	data, err := h.svc.Chart(c.Request().Context(), monitorID, from, to,
		window.width, chartIntervalMax)
	if err != nil {
		return mapMonitorError(c, err)
	}
	return c.JSON(http.StatusOK, measuredChartView(data, "local"))
}

func measuredChartView(data services.ChartData, scope string) chartDataView {
	buckets, intervals, unknown := data.Buckets, data.DowntimeIntervals, data.UnknownIntervals
	view := chartDataView{
		Buckets:           make([]chartBucketView, 0, len(buckets)),
		DowntimeIntervals: make([]downtimeIntervalView, 0, len(intervals)),
		UnknownIntervals:  make([]downtimeIntervalView, 0, len(unknown)),
		Scope:             scope,
		LatencyAvailable:  scope != "overall",
	}
	stamp := time.RFC3339
	if data.Coverage != nil {
		stamp = time.RFC3339Nano
		view.Coverage = &chartCoverageView{FirstAt: coverageTime(data.Coverage.FirstAt), LastAt: coverageTime(data.Coverage.LastAt), RunsTruncated: data.Coverage.RunsTruncated}
	}
	for _, b := range buckets {
		view.Buckets = append(view.Buckets, chartBucketView{
			Time: b.Time.UTC().Format(stamp),
			Min:  b.Min,
			Avg:  b.Avg,
			Max:  b.Max,
		})
	}
	for _, iv := range intervals {
		view.DowntimeIntervals = append(view.DowntimeIntervals, downtimeIntervalView{
			Start: iv.Start.UTC().Format(stamp),
			End:   iv.End.UTC().Format(stamp),
		})
	}
	for _, iv := range unknown {
		view.UnknownIntervals = append(view.UnknownIntervals, downtimeIntervalView{
			Start: iv.Start.UTC().Format(stamp),
			End:   iv.End.UTC().Format(stamp),
		})
	}
	return view
}

// ClearHistory handles DELETE /api/monitors/:id/heartbeats — removes all heartbeat
// rows. Admin-only: wiping a monitor's history is a destructive monitor mutation,
// and non-admins are read-only on monitors.
func (h *HeartbeatHandlers) ClearHistory(c echo.Context) error {
	monitorID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return badRequest(c, "invalid monitor id")
	}
	// View check FIRST, admin check second: a caller who cannot see the monitor
	// must get a 404 (it does not exist, as far as they are concerned) rather than
	// a 403 that confirms it does.
	if err := requireMonitorViewAccess(c, h.access, monitorID); err != nil {
		return err
	}
	if err := requireAdminAccess(c, h.access); err != nil {
		return err
	}
	if err := h.svc.ClearHistory(c.Request().Context(), monitorID); err != nil {
		return mapMonitorError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// heartbeatWindow returns the [from, to] query window for the last `hours`, in UTC.
//
// The UTC part is load-bearing, not cosmetic. Heartbeats are written with
// time.Now().UTC(), so the stored wall-clock is UTC. A local-zoned bound
// (time.Now(), which carries the server's zone) gets rendered into SQL as its
// LOCAL wall-clock, so the comparison window is silently shifted by the server's
// UTC offset. On a UTC+7 host that made every heartbeat from the last 7 hours
// invisible: the 1h/3h/6h chart ranges returned zero rows forever, while 24h
// still worked because its window was wide enough to reach back past the skew.
func heartbeatWindow(hours int) (from, to time.Time) {
	to = time.Now().UTC()
	from = to.Add(-time.Duration(hours) * time.Hour)
	return from, to
}

func parseHeartbeatHours(c echo.Context) int {
	hours := 24
	if h := c.QueryParam("hours"); h != "" {
		if v, parseErr := strconv.Atoi(h); parseErr == nil && v > 0 && v <= 720 {
			hours = v
		}
	}
	return hours
}

func parseHeartbeatLimit(c echo.Context) int {
	limit := 100
	if l := c.QueryParam("limit"); l != "" {
		if v, parseErr := strconv.Atoi(l); parseErr == nil && v > 0 {
			limit = v
			if limit > 500 {
				limit = 500
			}
		}
	}
	return limit
}

func parseHeartbeatOrder(c echo.Context) string {
	order := strings.ToLower(c.QueryParam("order"))
	if order == "" {
		order = "desc"
	}
	if order != "asc" && order != "desc" {
		order = "desc"
	}
	return order
}

func parseImportantOnly(c echo.Context) *bool {
	if imp := c.QueryParam("important"); imp != "" {
		v := strings.EqualFold(imp, "true") || imp == "1"
		return &v
	}
	return nil
}

func toHeartbeatViews(heartbeats []*domain.Heartbeat) []heartbeatView {
	views := make([]heartbeatView, 0, len(heartbeats))
	for _, hb := range heartbeats {
		views = append(views, heartbeatView{
			ID:               hb.ID,
			MonitorID:        hb.MonitorID,
			Status:           strings.ToLower(hb.Status.String()),
			Ping:             hb.Ping,
			Message:          hb.Msg,
			Time:             hb.Time.Format(time.RFC3339Nano),
			Important:        hb.Important,
			Scope:            "local",
			LatencyAvailable: true,
		})
	}
	return views
}

// toOverallHeartbeatViews renders the section-7.2 overall stream: policy
// segments with the unmeasured zero ping sentinel. The id is a 1-based window
// sequence (interval identity is not persisted), never an existing heartbeat
// row id.
func toOverallHeartbeatViews(rows []services.OverallHistoryRow, monitorID int64, limit int, order string, importantOnly *bool) []heartbeatView {
	filtered := make([]services.OverallHistoryRow, 0, len(rows))
	for _, row := range rows {
		if importantOnly != nil && *importantOnly && !row.Important {
			continue
		}
		filtered = append(filtered, row)
	}
	// Newest-first cap, then the requested order: the cap applies to the most
	// recent segments, same as the local row path.
	sort.SliceStable(filtered, func(i, j int) bool { return filtered[i].From.After(filtered[j].From) })
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		if order == "asc" {
			return filtered[i].From.Before(filtered[j].From)
		}
		return filtered[i].From.After(filtered[j].From)
	})
	views := make([]heartbeatView, 0, len(filtered))
	for i, row := range filtered {
		views = append(views, heartbeatView{
			ID:               int64(i + 1),
			MonitorID:        monitorID,
			Status:           overallStatusName(row.Status),
			Ping:             0,
			Message:          overallMessage(row),
			Time:             row.From.Format(time.RFC3339Nano),
			Important:        row.Important,
			Scope:            "overall",
			LatencyAvailable: false,
			FailingRegions:   toFailingRegionViews(row.Failing),
		})
	}
	return views
}

// overallMessage is the segment's reason code, or for a DOWN segment a sentence
// naming the regions that were down and why, e.g.
// "Down in Bangkok (http check DOWN: timed out), Tokyo".
func overallMessage(row services.OverallHistoryRow) string {
	if row.Status != domain.StatusDown {
		return row.Reason
	}
	if len(row.Failing) == 0 {
		if row.Reason != "" {
			return row.Reason
		}
		return "regional_down"
	}
	parts := make([]string, 0, len(row.Failing))
	for _, region := range row.Failing {
		part := region.Name
		if part == "" {
			part = region.ProbeID
		}
		if region.Message != "" {
			part += " (" + region.Message + ")"
		}
		parts = append(parts, part)
	}
	return "Down in " + strings.Join(parts, ", ")
}

func toFailingRegionViews(regions []services.OverallFailingRegion) []failingRegionView {
	views := make([]failingRegionView, 0, len(regions))
	for _, region := range regions {
		views = append(views, failingRegionView(region))
	}
	return views
}

// overallStatusName renders the lowercase regional vocabulary for overall
// segments; UNKNOWN stays visible.
func overallStatusName(status domain.Status) string {
	switch status {
	case domain.StatusUp, domain.StatusDown, domain.StatusPending, domain.StatusMaintenance:
		return strings.ToLower(status.String())
	default:
		return "unknown"
	}
}

// toOverallChartView renders the section-7.2 overall chart: no synthetic
// latency buckets, only the downtime and unknown intervals of the overall
// timeline (down/pending runs and unknown runs, mirroring the local detectors).
func toOverallChartView(intervals []domain.MonitorHealthInterval) chartDataView {
	view := chartDataView{
		Buckets:           []chartBucketView{},
		DowntimeIntervals: []downtimeIntervalView{},
		UnknownIntervals:  []downtimeIntervalView{},
		Scope:             "overall",
		LatencyAvailable:  false,
	}
	appendRuns := func(target *[]downtimeIntervalView, in []domain.MonitorHealthInterval) {
		for _, iv := range in {
			*target = append(*target, downtimeIntervalView{
				Start: iv.From.Format(time.RFC3339),
				End:   iv.To.Format(time.RFC3339),
			})
		}
	}
	appendRuns(&view.DowntimeIntervals, overallRuns(intervals, func(s domain.Status) bool {
		return s == domain.StatusDown || s == domain.StatusPending
	}))
	appendRuns(&view.UnknownIntervals, overallRuns(intervals, func(s domain.Status) bool {
		return s == domain.StatusUnknown
	}))
	return view
}

// overallRuns merges consecutive intervals matching pred into one run each.
func overallRuns(intervals []domain.MonitorHealthInterval, pred func(domain.Status) bool) []domain.MonitorHealthInterval {
	var runs []domain.MonitorHealthInterval
	for _, iv := range intervals {
		if !pred(iv.Status) {
			continue
		}
		if n := len(runs); n > 0 && runs[n-1].To.Equal(iv.From) {
			runs[n-1].To = iv.To
			continue
		}
		runs = append(runs, iv)
	}
	return runs
}

func filterHeartbeats(heartbeats []*domain.Heartbeat, importantOnly *bool) []*domain.Heartbeat {
	if importantOnly == nil || !*importantOnly {
		return heartbeats
	}
	out := make([]*domain.Heartbeat, 0, len(heartbeats))
	for _, hb := range heartbeats {
		if hb.Important {
			out = append(out, hb)
		}
	}
	return out
}

func sortHeartbeats(heartbeats []*domain.Heartbeat, order string) []*domain.Heartbeat {
	out := make([]*domain.Heartbeat, len(heartbeats))
	copy(out, heartbeats)
	// heartbeats.time is second-precision on MariaDB: beats written within the
	// same second carry an identical Time, so Time alone leaves the order to
	// sort.Slice. Tie-break on the monotonic id (AGENTS.md rule 8).
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			if order == "asc" {
				return out[i].Time.Before(out[j].Time)
			}
			return out[i].Time.After(out[j].Time)
		}
		if order == "asc" {
			return out[i].ID < out[j].ID
		}
		return out[i].ID > out[j].ID
	})
	return out
}

func limitHeartbeats(heartbeats []*domain.Heartbeat, limit int) []*domain.Heartbeat {
	if limit <= 0 || len(heartbeats) <= limit {
		return heartbeats
	}
	return heartbeats[:limit]
}
