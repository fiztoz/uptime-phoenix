package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type overallHistoryFake struct {
	result *services.OverallHistoryResult
	err    error
	calls  int
	// statusLimits are the limits of the status-only reads, in order.
	statusLimits []int
}

func (f *overallHistoryFake) AbsoluteOverallChart(context.Context, int64, int64, time.Time, time.Time, int) (*services.ChartData, error) {
	return nil, f.err
}
func (f *overallHistoryFake) OverallHistory(_ context.Context, _, _ int64, _, _ time.Time) (*services.OverallHistoryResult, error) {
	f.calls++
	return f.result, f.err
}

func (f *overallHistoryFake) OverallStatusHistory(_ context.Context, _, _ int64, _, _ time.Time, limit int) (*services.OverallHistoryResult, error) {
	f.calls++
	f.statusLimits = append(f.statusLimits, limit)
	return f.result, f.err
}

func overallHarness(t *testing.T, overall overallHistoryFake, rows []*domain.Heartbeat) *echo.Echo {
	t.Helper()
	return overallHarnessFor(t, &overall, rows)
}

func overallHarnessFor(t *testing.T, overall *overallHistoryFake, rows []*domain.Heartbeat) *echo.Echo {
	t.Helper()
	monRepo := newFakeMonitorRepo()
	owner := &domain.Monitor{UserID: 1, Name: "m", Type: "http", Active: true, Interval: 60}
	if err := monRepo.Create(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
	hbRepo := &hbWindowRepo{heartbeats: rows}
	hbSvc := services.NewHeartbeatService(hbRepo, newFakeMonitorBus())
	userRepo := memory.NewUserRepo()
	_ = userRepo.Create(context.Background(), &domain.User{Username: "admin", Active: true, IsAdmin: true})
	accessSvc := services.NewAccessService(userRepo, memory.NewUserPermissionRepo(), nil, monRepo)

	h := handlers.NewHeartbeatHandlers(hbSvc, accessSvc)
	h.SetOverall(overall)
	e := echo.New()
	e.HideBanner, e.HidePort = true, true
	g := e.Group("/api/monitors/:id/heartbeats", func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(handlers.ContextUserIDKey, int64(1))
			return next(c)
		}
	})
	g.GET("", h.ListByMonitor)
	g.GET("/chart", h.GetChartData)
	return e
}

// TestHeartbeatOverallStreamActivation pins the section-7.2 compatibility
// change for multi-probe monitors: the unqualified endpoints serve the
// policy-evaluated overall timeline with scope "overall", latency_available
// false and the unmeasured zero ping sentinel. UNKNOWN stays visible and the
// overall chart carries no synthetic latency buckets.
func TestHeartbeatOverallStreamActivation(t *testing.T) {
	base := time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)
	intervals := []domain.MonitorHealthInterval{
		{From: base, To: base.Add(30 * time.Minute), Status: domain.StatusUp},
		{From: base.Add(30 * time.Minute), To: base.Add(45 * time.Minute), Status: domain.StatusDown, Reason: "target_down"},
		{From: base.Add(45 * time.Minute), To: base.Add(60 * time.Minute), Status: domain.StatusDown, Reason: "target_down"},
		{From: base.Add(60 * time.Minute), To: base.Add(90 * time.Minute), Status: domain.StatusUnknown, Reason: "missing_snapshot_state"},
	}
	rows := []services.OverallHistoryRow{
		{From: base, Status: domain.StatusUp, Important: true},
		{From: base.Add(30 * time.Minute), Status: domain.StatusDown, Reason: "target_down", Important: true},
		{From: base.Add(45 * time.Minute), Status: domain.StatusDown, Reason: "target_down", Important: false},
		{From: base.Add(60 * time.Minute), Status: domain.StatusUnknown, Reason: "missing_snapshot_state", Important: true},
	}
	e := overallHarness(t, overallHistoryFake{result: &services.OverallHistoryResult{Rows: rows, Intervals: intervals}}, nil)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/monitors/1/heartbeats?order=asc", nil))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	var got []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("want 4 overall segments, got %d: %s", len(got), rec.Body.String())
	}
	for i, row := range got {
		if row["scope"] != "overall" || row["latency_available"] != false {
			t.Fatalf("row %d lost its section-7.2 markers: %v", i, row)
		}
		if row["ping"] != float64(0) {
			t.Fatalf("overall ping must be the unmeasured zero sentinel: %v", row)
		}
		if row["message"] == nil {
			t.Fatalf("overall rows must carry their bounded reason: %v", row)
		}
	}
	if got[3]["status"] != "unknown" {
		t.Fatalf("UNKNOWN must stay visible: %v", got[3])
	}
	if got[1]["id"] == got[2]["id"] {
		t.Fatalf("window sequence ids must be unique: %v", got)
	}

	// important=true keeps only status-change segments.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/monitors/1/heartbeats?important=true&order=asc", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("important filter: %s", rec.Body.String())
	}

	// The overall chart has no synthetic latency buckets and merges consecutive
	// same-kind segments into single runs.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/monitors/1/heartbeats/chart", nil))
	var chart struct {
		Buckets           []map[string]any `json:"buckets"`
		DowntimeIntervals []map[string]any `json:"downtime_intervals"`
		UnknownIntervals  []map[string]any `json:"unknown_intervals"`
		Scope             string           `json:"scope"`
		LatencyAvailable  bool             `json:"latency_available"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chart); err != nil {
		t.Fatal(err)
	}
	if chart.Scope != "overall" || chart.LatencyAvailable {
		t.Fatalf("overall chart markers: %s", rec.Body.String())
	}
	if len(chart.Buckets) != 0 {
		t.Fatalf("overall chart must not synthesize latency buckets: %s", rec.Body.String())
	}
	if len(chart.DowntimeIntervals) != 1 || len(chart.UnknownIntervals) != 1 {
		t.Fatalf("downtime/unknown runs must merge and stay visible: %s", rec.Body.String())
	}
}

// Overall DOWN rows used to have an empty message (GitHub #381).
func TestHeartbeatOverallDownRowsExplainThemselves(t *testing.T) {
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	rows := []services.OverallHistoryRow{
		{From: base, Status: domain.StatusPending, Reason: "unconfirmed_checks", Important: true},
		{From: base.Add(time.Minute), Status: domain.StatusDown, Important: true, Failing: []services.OverallFailingRegion{
			{ProbeID: "p1", Name: "Bangkok", Message: "http check DOWN: timed out"}, {ProbeID: "p2"},
		}},
		{From: base.Add(2 * time.Minute), Status: domain.StatusUp, Important: true},
		{From: base.Add(3 * time.Minute), Status: domain.StatusDown, Important: true},
	}
	e := overallHarness(t, overallHistoryFake{result: &services.OverallHistoryResult{Rows: rows}}, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/monitors/1/heartbeats?important=true&order=asc", nil))
	var got []struct {
		Message        string `json:"message"`
		FailingRegions []struct {
			ProbeID string `json:"probe_id"`
			Name    string `json:"name"`
			Message string `json:"message"`
		} `json:"failing_regions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"unconfirmed_checks", "Down in Bangkok (http check DOWN: timed out), p2", "", "regional_down"}
	if len(got) != len(want) {
		t.Fatalf("got %d rows: %s", len(got), rec.Body.String())
	}
	for i, row := range got {
		if row.Message != want[i] {
			t.Errorf("row %d message %q, want %q", i, row.Message, want[i])
		}
	}
	if regions := got[1].FailingRegions; len(regions) != 2 || regions[0].Name != "Bangkok" || regions[0].Message != "http check DOWN: timed out" || regions[1].ProbeID != "p2" {
		t.Fatalf("failing regions: %+v", regions)
	}
	if strings.Count(rec.Body.String(), `"failing_regions"`) != 1 {
		t.Fatalf("only an explained DOWN row carries failing_regions: %s", rec.Body.String())
	}
}

// TestHeartbeatLocalStreamKeepsMeasuredLatency proves the local-only contract:
// today's measured rows and buckets are preserved and only gain markers.
func TestHeartbeatLocalStreamKeepsMeasuredLatency(t *testing.T) {
	rows := []*domain.Heartbeat{{
		ID: 7, MonitorID: 1, Status: domain.StatusUp, Ping: 42,
		Time: time.Now().UTC().Add(-30 * time.Second),
	}}
	e := overallHarness(t, overallHistoryFake{result: &services.OverallHistoryResult{LocalOnly: true}}, rows)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/monitors/1/heartbeats", nil))
	var got []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("%s", rec.Body.String())
	}
	row := got[0]
	if row["scope"] != "local" || row["latency_available"] != true {
		t.Fatalf("local markers: %v", row)
	}
	if row["ping"] != float64(42) || row["id"] != float64(7) {
		t.Fatalf("local measured rows must be preserved: %v", row)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/monitors/1/heartbeats/chart?hours=1", nil))
	var chart struct {
		Buckets          []map[string]any `json:"buckets"`
		Scope            string           `json:"scope"`
		LatencyAvailable bool             `json:"latency_available"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chart); err != nil {
		t.Fatal(err)
	}
	if chart.Scope != "local" || !chart.LatencyAvailable {
		t.Fatalf("local chart markers: %s", rec.Body.String())
	}
	if len(chart.Buckets) == 0 {
		t.Fatalf("local chart keeps today's measured buckets: %s", rec.Body.String())
	}
}

// TestHeartbeatOverallFailureIsNotServedAsLocal pins the GitHub #193 decision:
// when the overall history of a multi-probe monitor cannot be reconstructed,
// the endpoints fail loudly. Local rows are one member's measurements, not the
// policy-evaluated overall status (an any_down monitor can be DOWN while its
// local checks are UP), so serving them in its place would misreport health.
// The detail page shows the error with a Retry instead.
func TestHeartbeatOverallFailureIsNotServedAsLocal(t *testing.T) {
	rows := []*domain.Heartbeat{{
		ID: 7, MonitorID: 1, Status: domain.StatusUp, Ping: 42,
		Time: time.Now().UTC().Add(-30 * time.Second),
	}}
	e := overallHarness(t, overallHistoryFake{err: errors.New("load coherent regional history: context canceled")}, rows)
	for _, path := range []string{"/api/monitors/1/heartbeats", "/api/monitors/1/heartbeats/chart"} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s: want 500, got %d %s", path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "context canceled") {
			t.Fatalf("%s: internal error detail leaked: %s", path, rec.Body.String())
		}
	}
}

// Status changes and the overall chart need no evidence for the time between
// changes. Reading it anyway made a monitor's page take minutes to open.
func TestHeartbeatOverallStatusReads(t *testing.T) {
	overall := &overallHistoryFake{result: &services.OverallHistoryResult{Rows: []services.OverallHistoryRow{}}}
	e := overallHarnessFor(t, overall, nil)
	for _, tc := range []struct {
		path string
		want []int
	}{
		{"/api/monitors/1/heartbeats?hours=720&limit=100&important=true", []int{100}},
		{"/api/monitors/1/heartbeats/chart?hours=720", []int{0}},
		// Every segment is listed here, not only the changes of status.
		{"/api/monitors/1/heartbeats?hours=720&limit=100", nil},
	} {
		overall.calls, overall.statusLimits = 0, nil
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if overall.calls != 1 || !slices.Equal(overall.statusLimits, tc.want) {
			t.Fatalf("%s: %d reads, status reads with limits %v, want %v", tc.path, overall.calls, overall.statusLimits, tc.want)
		}
	}
}
