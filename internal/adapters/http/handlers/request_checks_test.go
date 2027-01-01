package handlers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
)

// decodeSingleError asserts that a refused request carries one error object and
// nothing after it.
func decodeSingleError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	decoder := json.NewDecoder(rec.Body)
	if err := decoder.Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error == "" {
		t.Fatal("refused request has no error message")
	}
	if decoder.More() {
		t.Fatal("refused request was answered a second time after its error")
	}
	return body.Error
}

func TestAlertHandlers_ListStopsAtInvalidFilter(t *testing.T) {
	h := newAlertHTTPHarness(t)
	for _, query := range []string{
		"limit=abc", "limit=-1", "limit=501", "offset=abc", "offset=-1",
		"status=unknown", "status=firing,unknown", "monitor_id=abc", "monitor_id=0",
	} {
		t.Run(query, func(t *testing.T) {
			rec := h.do(t, http.MethodGet, "/api/alerts?"+query, h.memberToken, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			decodeSingleError(t, rec)
		})
	}
}

func TestMaintenanceHandlers_RefusedMonitorSetStoresNothing(t *testing.T) {
	h := newMaintenanceHarness(t)
	now := time.Now().UTC()
	window := func(title string, monitorID int64) map[string]any {
		return map[string]any{
			"title": title, "strategy": "single", "active": true,
			"start_date":  now.Add(-time.Hour).Format(time.RFC3339),
			"end_date":    now.Add(time.Hour).Format(time.RFC3339),
			"monitor_ids": []int64{monitorID},
		}
	}

	rec := h.do(t, http.MethodPost, "/api/maintenance", h.tokenB, window("refused", h.monitorAID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("create = %d, want 404", rec.Code)
	}
	decodeSingleError(t, rec)
	windows, err := h.maintSvc.ListAll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) != 0 {
		t.Fatalf("a refused create stored %d windows", len(windows))
	}

	rec = h.do(t, http.MethodPost, "/api/maintenance", h.tokenB, window("kept", h.monitorBID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var created handlers.MaintenanceView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	rec = h.do(t, http.MethodPut, "/api/maintenance/"+strconv.FormatInt(created.ID, 10), h.tokenB, window("changed", h.monitorAID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("update = %d, want 404", rec.Code)
	}
	decodeSingleError(t, rec)
	stored, err := h.maintSvc.GetByID(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Title != "kept" {
		t.Fatalf("a refused update renamed the window to %q", stored.Title)
	}
	linked, err := h.maintSvc.ListMonitorIDs(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertMaintenanceMonitorIDs(t, linked, []int64{h.monitorBID})
}

func TestNotificationHandlers_MalformedLinkBodyChangesNothing(t *testing.T) {
	h := newNotifHTTPHarness(t)
	id := h.createNotif(t, h.tokenB, "ops")
	path := "/api/notifications/" + strconv.FormatInt(id, 10) + "/monitor/" + strconv.FormatInt(h.monitorBID, 10)

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"include_target":`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(echo.HeaderAuthorization, "Bearer "+h.tokenB)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("attach = %d, want 400", rec.Code)
	}
	decodeSingleError(t, rec)
	if h.monLinks.hasLink(h.monitorBID, id) {
		t.Fatal("a refused attach linked the channel")
	}
}

func TestInvestigationHandlers_StopAtInvalidArgument(t *testing.T) {
	e := echo.New()
	signedIn := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.Set(handlers.ContextUserIDKey, int64(1))
			return next(c)
		}
	}
	// A nil service panics when a refused request still reaches it.
	e.GET("/monitors/:id/investigate", handlers.InvestigateMonitor(nil), signedIn)
	e.GET("/monitors/:id/timeline", handlers.MonitorTimeline(nil), signedIn)
	e.GET("/monitors/:id/related", handlers.RelatedFailures(nil, nil), signedIn)
	for _, path := range []string{
		"/monitors/0/investigate", "/monitors/1/investigate?other=1", "/monitors/1/investigate?before_id=5",
		"/monitors/1/investigate?before_time=2026-01-01T00:00:00Z&before_id=x",
		"/monitors/x/timeline", "/monitors/1/timeline?before_id=5", "/monitors/1/related?from=",
	} {
		t.Run(path, func(t *testing.T) {
			defer func() {
				if recover() != nil {
					t.Error("a refused request still reached the service")
				}
			}()
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			decodeSingleError(t, rec)
		})
	}
}

// Values the configuration of a region cannot carry are refused when they are
// saved, on create and on update alike.
func TestSettingsOutsideTheLimitsAreRefused(t *testing.T) {
	h := newMonitorHarness(t)
	create := func(extra map[string]any) *httptest.ResponseRecorder {
		body := map[string]any{"name": "m", "type": "http", "interval": 60, "timeout": 30, "config": map[string]any{"url": "https://example.com"}}
		for key, value := range extra {
			body[key] = value
		}
		return h.do(t, http.MethodPost, "/api/monitors", body)
	}
	rec := create(map[string]any{"name": strings.Repeat("ก", 255), "max_retries": 3})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create within the limits = %d (%s)", rec.Code, rec.Body)
	}
	var created handlers.MonitorView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	path := "/api/monitors/" + strconv.FormatInt(created.ID, 10)

	codes := make([]string, 65)
	for i := range codes {
		codes[i] = strconv.Itoa(200 + i)
	}
	for name, change := range map[string]map[string]any{
		"long name":        {"name": strings.Repeat("ก", 256)},
		"blank name":       {"name": "  "},
		"long description": {"description": strings.Repeat("a", 16<<10+1)},
		"long owner":       {"owner": strings.Repeat("a", 16<<10+1)},
		"many retries":     {"max_retries": 1 << 32},
		"many codes":       {"accepted_statuscodes": codes},
		"large settings":   {"config": map[string]any{"url": "https://example.com", "body": strings.Repeat("a", 64<<10)}},
	} {
		if rec := create(change); rec.Code != http.StatusBadRequest {
			t.Errorf("create with %s = %d, want 400", name, rec.Code)
		}
		if rec := h.do(t, http.MethodPut, path, change); rec.Code != http.StatusBadRequest {
			t.Errorf("update with %s = %d, want 400", name, rec.Code)
		}
	}
	if rec := create(map[string]any{"max_retries": -1}); rec.Code != http.StatusBadRequest {
		t.Errorf("create with negative retries = %d, want 400", rec.Code)
	}
	stored, err := h.svc.GetByID(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != strings.Repeat("ก", 255) || stored.MaxRetries != 3 {
		t.Fatal("a refused update changed the monitor")
	}

	// A value stored before the limits existed must not block a pause.
	stored.MaxRetries, stored.Description = -1, strings.Repeat("a", 17<<10)
	if err := h.repo.Update(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	if rec := h.do(t, http.MethodPut, path, map[string]any{"active": false}); rec.Code != http.StatusOK {
		t.Fatalf("pause = %d (%s)", rec.Code, rec.Body)
	}

	n := newNotifHTTPHarness(t)
	rec = n.do(t, http.MethodPost, "/api/notifications", n.tokenB, map[string]any{"name": strings.Repeat("ก", 256), "type": "webhook", "config": map[string]any{"url": "https://example.com/hook"}})
	if rec.Code != http.StatusBadRequest || n.repo.count() != 0 {
		t.Fatalf("channel with a long name = %d, %d stored", rec.Code, n.repo.count())
	}
}
