package repository_test

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	httppkg "github.com/fiztoz/uptime-phoenix/internal/adapters/http"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/http/handlers"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestM5HistoryAPI drives the relationship-checked regional history and chart
// routes through the production Echo router on both engines. Every row must
// satisfy the frozen M0 regional heartbeat decoder and every unrelated probe
// must read exactly like a missing one.
func TestM5HistoryAPI(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := newReplayFixture(t, engine)
			activateReplayConfig(t, r)
			events := make([]domain.ProbeReplayEvent, 0, 3)
			for i := 1; i <= 3; i++ {
				ev := r.observation(int64(i))
				// The newest two events deliberately share a stored timestamp.
				at := r.at.Add(time.Duration(min(i, 2)) * time.Second)
				ev.ObservedAt = at
				ev.Observation.ObservedAt = at
				ev.Observation.ReceivedAt = at.Add(2 * time.Second)
				switch i {
				case 2:
					ev.Observation.Status, ev.Observation.RawStatus = domain.StatusDown, domain.StatusDown
					ev.Observation.DownCount = 1
					ev.Observation.Message = "timeout"
					ev.Observation.Important = true
				case 3:
					ev.Observation.Status, ev.Observation.RawStatus = domain.StatusMaintenance, domain.StatusMaintenance
					ev.Observation.Message = "maintenance"
				default:
					ev.Observation.Message = "OK"
				}
				events = append(events, ev)
			}
			r.ingest(t, r.batch(events...))

			var repos repositorySet
			if engine == "sqlite" {
				repos = sqliteRepositorySet(sqlite.NewRepository(r.f.db))
			} else {
				repos = mariadbRepositorySet(mariadb.NewRepository(r.f.db))
			}
			ctx := t.Context()
			viewer := r.f.user(t)
			outsider := r.f.user(t)
			if err := repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: viewer, MonitorID: &r.monitor}); err != nil {
				t.Fatal(err)
			}
			access := services.NewAccessService(repos.users, repos.userPermissions, repos.monitorGroups, repos.monitors)
			health := services.NewMonitorHealthService(repos.monitors, r.f.assignments, r.f.commits, access)
			health.SetProjections(r.f.projections)
			reader := services.NewMonitorRegionalService(health, r.f.registry)
			reader.SetHistory(repository.NewRegionalCommitStore(r.f.db), r.f.assignments)
			hbHandlers := handlers.NewHeartbeatHandlers(services.NewHeartbeatService(repos.heartbeats, nil), access)
			hbHandlers.SetOverall(reader)
			jwt := auth.NewJWTAuthenticator(strings.Repeat("m5-history-test-key", 4), 1, repos.users)
			authSvc := services.NewAuthService(repos.users, nil, jwt, nil)
			viewerToken, err := jwt.IssueSession(ctx, viewer)
			if err != nil {
				t.Fatal(err)
			}
			outsiderToken, err := jwt.IssueSession(ctx, outsider)
			if err != nil {
				t.Fatal(err)
			}
			router := func(enabled bool) http.Handler {
				return httppkg.NewRouter(
					handlers.NewHealthHandlers(func() bool { return true }), handlers.NewAuthHandlers(authSvc), nil, nil, nil,
					nil, nil, nil, nil, nil,
					nil, nil, nil, nil, hbHandlers,
					nil, nil, nil, nil, nil,
					nil, nil, nil, nil, nil,
					authSvc, access, nil, nil, embed.FS{}, httppkg.RouterOptions{RegionalMonitors: handlers.NewMonitorRegionalHandlers(reader, enabled)}, nil, "")
			}
			e := router(true)
			related := r.session.ProbeID
			request := func(handler http.Handler, path, token string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				return rec
			}

			t.Run("AbsoluteWindows", func(t *testing.T) {
				verifyAbsoluteHistoryAPI(t, r, repos, viewer, func(path string) *httptest.ResponseRecorder { return request(e, path, viewerToken) })
			})
			historyPath := fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats?order=asc", r.monitor, related)
			chartPath := fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats/chart", r.monitor, related)
			absoluteQuery := "?from=2026-03-01T00:00:00Z&to=2026-03-02T00:00:00Z"
			for _, path := range []string{historyPath, chartPath, chartPath + absoluteQuery, fmt.Sprintf("/api/monitors/%d/heartbeats/chart", r.monitor) + absoluteQuery} {
				if rec := request(e, path, ""); rec.Code != 401 {
					t.Fatalf("missing authentication: %d %s", rec.Code, rec.Body.String())
				}
				if rec := request(e, path, "invalid"); rec.Code != 401 {
					t.Fatalf("invalid authentication: %d", rec.Code)
				}
				if rec := request(e, path, outsiderToken); rec.Code != 404 {
					t.Fatalf("ungranted monitor must read missing: %d %s", rec.Code, rec.Body.String())
				} else if strings.Contains(path, "/probes/") && !strings.Contains(rec.Body.String(), "monitor_not_found") {
					t.Fatalf("ungranted monitor leaked a different answer: %s", rec.Body.String())
				}
			}

			rec := request(e, historyPath, viewerToken)
			if rec.Code != 200 {
				t.Fatalf("history: %d %s", rec.Code, rec.Body.String())
			}
			var rows []json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 3 {
				t.Fatalf("want 3 rows, got %d: %s", len(rows), rec.Body.String())
			}
			statuses := make([]string, 0, 3)
			for i, raw := range rows {
				row, err := probe.DecodeRegionalHeartbeat(raw)
				if err != nil {
					t.Fatalf("row %d violates the frozen decoder: %v\n%s", i, err, raw)
				}
				if row.ProbeID != related || row.MonitorID != r.monitor {
					t.Fatalf("row %d identity: %+v", i, row)
				}
				statuses = append(statuses, row.Status)
			}
			if statuses[0] != "up" || statuses[1] != "down" || statuses[2] != "maintenance" {
				t.Fatalf("lowercase regional status vocabulary broken: %v", statuses)
			}

			// Exercise selection and presentation through the real replay store,
			// service and authenticated router on each supported database.
			var allRows []handlers.RegionalHeartbeatView
			if err := json.Unmarshal(rec.Body.Bytes(), &allRows); err != nil {
				t.Fatal(err)
			}
			if allRows[1].Time != allRows[2].Time || allRows[1].ID >= allRows[2].ID {
				t.Fatalf("fixture must have increasing IDs with identical newest times: %+v", allRows)
			}
			for _, tc := range []struct {
				query string
				want  []int64
			}{
				{"order=desc&limit=1", []int64{allRows[2].ID}},
				{"order=asc&limit=1", []int64{allRows[2].ID}},
				{"order=desc&limit=2", []int64{allRows[2].ID, allRows[1].ID}},
				{"order=asc&limit=2", []int64{allRows[1].ID, allRows[2].ID}},
				{"order=desc&limit=3", []int64{allRows[2].ID, allRows[1].ID, allRows[0].ID}},
				{"order=asc&limit=3", []int64{allRows[0].ID, allRows[1].ID, allRows[2].ID}},
			} {
				t.Run(tc.query, func(t *testing.T) {
					path := fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats?%s", r.monitor, related, tc.query)
					response := request(e, path, viewerToken)
					if response.Code != http.StatusOK {
						t.Fatalf("history: %d %s", response.Code, response.Body.String())
					}
					var selected []handlers.RegionalHeartbeatView
					if err := json.Unmarshal(response.Body.Bytes(), &selected); err != nil {
						t.Fatal(err)
					}
					got := make([]int64, len(selected))
					for i, row := range selected {
						got[i] = row.ID
					}
					if !slices.Equal(got, tc.want) {
						t.Fatalf("IDs = %v, want %v", got, tc.want)
					}
				})
			}

			// A probe that never belonged to this monitor reads exactly like a
			// missing one, with no evidence read behind it.
			unknownPath := fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats", r.monitor, probeRegistryID2)
			rec = request(e, unknownPath, viewerToken)
			if rec.Code != 404 || !strings.Contains(rec.Body.String(), "probe_not_found") {
				t.Fatalf("unrelated probe: %d %s", rec.Code, rec.Body.String())
			}

			rec = request(e, fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats/chart", r.monitor, related), viewerToken)
			if rec.Code != 200 {
				t.Fatalf("chart: %d %s", rec.Code, rec.Body.String())
			}

			// Section 7.2 activation: this monitor has a remote member, so the
			// unqualified endpoints serve the overall stream with the unmeasured
			// zero ping and no synthetic latency buckets.
			overallPath := fmt.Sprintf("/api/monitors/%d/heartbeats", r.monitor)
			rec = request(e, overallPath, viewerToken)
			if rec.Code != 200 {
				t.Fatalf("overall list: %d %s", rec.Code, rec.Body.String())
			}
			var overallRows []map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &overallRows); err != nil {
				t.Fatal(err)
			}
			if len(overallRows) == 0 {
				t.Fatalf("overall timeline must not be empty for a multi-probe monitor: %s", rec.Body.String())
			}
			for i, row := range overallRows {
				if row["scope"] != "overall" || row["latency_available"] != false {
					t.Fatalf("row %d lost its section-7.2 markers: %v", i, row)
				}
				if row["ping"] != float64(0) {
					t.Fatalf("row %d must carry the unmeasured zero sentinel: %v", i, row)
				}
			}
			rec = request(e, overallPath+"/chart", viewerToken)
			if rec.Code != 200 {
				t.Fatalf("overall chart: %d %s", rec.Code, rec.Body.String())
			}
			var overallChart struct {
				Buckets           []json.RawMessage `json:"buckets"`
				DowntimeIntervals []json.RawMessage `json:"downtime_intervals"`
				UnknownIntervals  []json.RawMessage `json:"unknown_intervals"`
				Scope             string            `json:"scope"`
				LatencyAvailable  bool              `json:"latency_available"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &overallChart); err != nil {
				t.Fatal(err)
			}
			if overallChart.Scope != "overall" || overallChart.LatencyAvailable || len(overallChart.Buckets) != 0 {
				t.Fatalf("overall chart must carry no synthetic latency: %s", rec.Body.String())
			}
			if overallChart.DowntimeIntervals == nil || overallChart.UnknownIntervals == nil {
				t.Fatalf("chart arrays must never be null: %s", rec.Body.String())
			}

			// Relationship is historical: unassigning the probe must not erase
			// access to the evidence it produced while assigned.
			set, err := r.f.assignments.GetByMonitorID(ctx, r.monitor)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.f.assignments.Replace(ctx, r.monitor, set.Revision, []string{domain.LocalProbeID}, set.HealthPolicy); err != nil {
				t.Fatal(err)
			}
			rec = request(e, historyPath, viewerToken)
			if rec.Code != 200 || len(rec.Body.Bytes()) == 0 {
				t.Fatalf("historical relationship lost: %d %s", rec.Code, rec.Body.String())
			}
			rec = request(e, unknownPath, viewerToken)
			if rec.Code != 404 {
				t.Fatalf("unrelated probe after unassign: %d %s", rec.Code, rec.Body.String())
			}

			verifyFullRegionalChart(t, r, func(hours int) *httptest.ResponseRecorder {
				path := fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats/chart?hours=%d", r.monitor, related, hours)
				return request(e, path, viewerToken)
			})

			if rec := request(router(false), historyPath, viewerToken); rec.Code != 503 || !strings.Contains(rec.Body.String(), "probes_disabled") {
				t.Fatalf("disabled routes: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// verifyFullRegionalChart drives the HTTP endpoint with more measured
// observations in one bucket than the former cap on the entire chart.
func verifyFullRegionalChart(t *testing.T, r replayFixture, request func(hours int) *httptest.ResponseRecorder) {
	t.Helper()
	type sample struct {
		MonitorID, AssignmentGeneration, ConfigRevision, Seq int64
		ProbeID, StreamID, Message                           string
		Status, RawStatus                                    domain.Status
		DownCount, Ping                                      int
		ObservedAt, ReceivedAt                               time.Time
	}
	late := r.at.Truncate(time.Hour).Add(-time.Hour)
	// One microsecond before an hour boundary must stay in the preceding
	// bucket on both engines, including SQLite's fractional time parser.
	early := late.Add(-48*time.Hour - time.Microsecond)
	rows := make([]sample, 0, 2006)
	add := func(at time.Time, probe string, status domain.Status, ping int) {
		rows = append(rows, sample{
			MonitorID: r.monitor, ProbeID: probe, StreamID: "8cb9c6f1-9765-4e69-9911-594943d28219",
			AssignmentGeneration: 1, Seq: int64(len(rows) + 1), Status: status, RawStatus: status,
			ObservedAt: at, ReceivedAt: at, Ping: ping,
		})
	}
	add(early, r.session.ProbeID, domain.StatusDown, 13)
	add(early, r.session.ProbeID, domain.StatusPending, 0)
	add(early, r.session.ProbeID, domain.StatusUnknown, 0)
	for i := 1; i <= 2001; i++ {
		add(late, r.session.ProbeID, domain.StatusUp, i)
	}
	add(late, domain.LocalProbeID, domain.StatusUp, 9000)
	add(late.Add(-8*24*time.Hour), r.session.ProbeID, domain.StatusUp, 9000)
	if _, err := r.f.db.NewInsert().Model(&rows).ModelTableExpr("probe_observations").Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	// All three early samples share a microsecond. DOWN/PENDING form one
	// run, followed by UNKNOWN by insertion ID. Cap the runs, not the bucket.
	clock := time.FixedZone("UTC+7", 7*60*60)
	from, to := early.Add(-time.Microsecond).In(clock), early.In(clock)
	buckets, newest, err := repository.NewRegionalCommitStore(r.f.db).AggregateRegionalChart(t.Context(), r.monitor, r.session.ProbeID, from, to, time.Hour, 1)
	if err != nil || len(buckets) != 1 || buckets[0].PingSum != 13 || len(newest) != 1 ||
		newest[0].Kind != ports.StatusRunUnknown || !newest[0].Start.Equal(early) || !newest[0].End.Equal(early) {
		t.Fatalf("regional chart tie or inclusive UTC bound: buckets=%v runs=%v err=%v", buckets, newest, err)
	}
	parse := func(hours int) (map[time.Time][3]float64, []domain.Status) {
		t.Helper()
		rec := request(hours)
		if rec.Code != http.StatusOK {
			t.Fatalf("regional chart: %d %s", rec.Code, rec.Body.String())
		}
		var chart struct {
			Buckets []struct {
				Time          time.Time
				Min, Avg, Max float64
			}
			Downtime         []struct{ Start, End time.Time } `json:"downtime_intervals"`
			Unknown          []struct{ Start, End time.Time } `json:"unknown_intervals"`
			Scope            string
			LatencyAvailable bool `json:"latency_available"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &chart); err != nil {
			t.Fatal(err)
		}
		if chart.Scope != "regional" || !chart.LatencyAvailable {
			t.Fatalf("invalid chart source: %+v", chart)
		}
		buckets := make(map[time.Time][3]float64, len(chart.Buckets))
		for _, b := range chart.Buckets {
			if b.Min == 9000 || b.Max == 9000 {
				t.Fatalf("unrelated evidence in bucket: %+v", b)
			}
			buckets[b.Time] = [3]float64{b.Min, b.Avg, b.Max}
		}
		var earlyRuns []domain.Status
		for _, run := range chart.Downtime {
			if run.Start.Equal(early.Truncate(time.Second)) && run.End.Equal(run.Start) {
				earlyRuns = append(earlyRuns, domain.StatusDown)
			}
		}
		for _, run := range chart.Unknown {
			if run.Start.Equal(early.Truncate(time.Second)) && run.End.Equal(run.Start) {
				earlyRuns = append(earlyRuns, domain.StatusUnknown)
			}
		}
		return buckets, earlyRuns
	}
	week, runs := parse(168)
	if week[early.Truncate(time.Hour)] != [3]float64{13, 13, 13} || week[late] != [3]float64{1, 1001, 2001} ||
		!slices.Equal(runs, []domain.Status{domain.StatusDown, domain.StatusUnknown}) {
		t.Fatalf("week chart buckets=%v, early runs=%v", week, runs)
	}
	day, runs := parse(24)
	if _, included := day[early.Truncate(time.Hour)]; included || len(runs) != 0 || day[late] != [3]float64{1, 1001, 2001} {
		t.Fatalf("day chart buckets=%v, early runs=%v", day, runs)
	}
}
