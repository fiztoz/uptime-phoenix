package repository_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func verifyAbsoluteHistoryAPI(t *testing.T, r replayFixture, repos repositorySet, userID int64, get func(string) *httptest.ResponseRecorder) {
	t.Helper()
	ctx := t.Context()
	from := time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC)
	to := from.Add(47 * time.Hour)
	first, last := from.Add(time.Minute), to.Add(-time.Minute)
	local := createMonitor(t, ctx, repos, userID, "absolute range")
	probe := r.session.ProbeID
	scopePath := fmt.Sprintf("/api/monitors/%d/heartbeats/chart", local.ID)
	regionalPath := fmt.Sprintf("/api/monitors/%d/probes/%s/heartbeats/chart", r.monitor, probe)
	overallPath := fmt.Sprintf("/api/monitors/%d/heartbeats/chart", r.monitor)
	if err := repos.userPermissions.Grant(ctx, &domain.UserPermission{UserID: userID, MonitorID: &local.ID}); err != nil {
		t.Fatal(err)
	}
	// A healthy zero-latency observation still establishes evidence coverage.
	for i, sample := range []struct {
		at     time.Time
		status domain.Status
		ping   int
	}{
		{from.Add(-time.Second), domain.StatusDown, 9000}, {first, domain.StatusUp, 0},
		{first.Add(time.Second), domain.StatusDown, 8}, {first.Add(2 * time.Second), domain.StatusUp, 20},
		{last, domain.StatusUnknown, 0}, {to, domain.StatusDown, 9000},
	} {
		err := repos.heartbeats.Save(ctx, &domain.Heartbeat{MonitorID: local.ID, Time: sample.at, Status: sample.status, Ping: sample.ping})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.f.db.ExecContext(ctx, `INSERT INTO probe_observations(monitor_id,probe_id,assignment_generation,stream_id,seq,config_revision,status,raw_status,down_count,ping,message,observed_at,received_at) VALUES (?,?,?,?,?,1,?,?,0,?,'',?,?)`, r.monitor, probe, 1, probe, int64(9000+i), sample.status, sample.status, sample.ping, sample.at, sample.at)
		if err != nil {
			t.Fatal(err)
		}
	}
	policy := func(start, end time.Time, status domain.Status) domain.MonitorHealthInterval {
		return domain.MonitorHealthInterval{From: start, To: end, Status: status, Policy: domain.HealthPolicyAnyDown, PolicyRevision: 1, Reason: "evidence"}
	}
	store := repository.NewRegionalCommitStore(r.f.db)
	err := store.ReplaceHealthHistory(ctx, r.monitor, from.Add(-time.Hour), to.Add(time.Hour), []domain.MonitorHealthInterval{
		policy(first, first.Add(time.Minute), domain.StatusDown),
		policy(first.Add(time.Minute), first.Add(2*time.Minute), domain.StatusPending),
		policy(first.Add(3*time.Minute), first.Add(4*time.Minute), domain.StatusDown),
		policy(last, to.Add(time.Minute), domain.StatusUnknown),
	})
	if err != nil {
		t.Fatal(err)
	}
	type interval struct{ Start, End time.Time }
	type chart struct {
		Scope   string
		Latency bool `json:"latency_available"`
		Buckets []struct {
			Time          time.Time
			Min, Avg, Max float64
		}
		Downtime []interval `json:"downtime_intervals"`
		Unknown  []interval `json:"unknown_intervals"`
		Coverage *struct {
			First     *time.Time `json:"first_at"`
			Last      *time.Time `json:"last_at"`
			Truncated bool       `json:"runs_truncated"`
		}
	}
	read := func(path, rangeQuery string) chart {
		t.Helper()
		res := get(path + "?" + rangeQuery)
		if res.Code != http.StatusOK {
			t.Fatalf("chart %s: %d %s", path, res.Code, res.Body.String())
		}
		var data chart
		if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	// US spring-forward: these two local 01:30 instants are 47 hours apart.
	rangeQuery := url.Values{"from": {"2026-03-08T01:30:00-05:00"}, "to": {"2026-03-10T01:30:00-04:00"}}.Encode()
	for scope, path := range map[string]string{"local": scopePath, "regional": regionalPath, "overall": overallPath} {
		data := read(path, rangeQuery)
		if data.Scope != scope || data.Latency != (scope != "overall") || data.Coverage == nil || data.Coverage.First == nil || !data.Coverage.First.Equal(first) || data.Coverage.Last == nil || data.Coverage.Truncated {
			t.Fatalf("%s scope/coverage %+v", scope, data)
		}
		if scope == "overall" {
			if !data.Coverage.Last.Equal(to) || len(data.Buckets) != 0 || len(data.Downtime) != 2 || !data.Downtime[0].End.Equal(first.Add(2*time.Minute)) || len(data.Unknown) != 1 || !data.Unknown[0].End.Equal(to) {
				t.Fatalf("overall intervals %+v", data)
			}
		} else if !data.Coverage.Last.Equal(last) || len(data.Buckets) != 1 || !data.Buckets[0].Time.Equal(from) || data.Buckets[0].Min != 8 || data.Buckets[0].Avg != 14 || data.Buckets[0].Max != 20 || len(data.Unknown) != 1 || len(data.Downtime) != 1 {
			t.Fatalf("%s measurements %+v", scope, data)
		}
		empty := read(path, "from=2026-03-01T00:00:00Z&to=2026-03-02T00:00:00Z")
		if empty.Coverage == nil || empty.Coverage.First != nil || empty.Coverage.Last != nil || len(empty.Buckets)+len(empty.Downtime)+len(empty.Unknown) != 0 {
			t.Fatalf("fabricated %s coverage: %+v", scope, empty)
		}
	}
	limited, err := store.AbsoluteOverallChart(ctx, r.monitor, from, to, 1)
	if err != nil || !limited.RunsTruncated || len(limited.Runs) != 1 || limited.Runs[0].Kind != ports.StatusRunUnknown {
		t.Fatal("bounded overall status runs", limited, err)
	}
	limited, err = store.AbsoluteRegionalChart(ctx, r.monitor, probe, from, to, time.Hour, 1)
	if err != nil || !limited.RunsTruncated || len(limited.Runs) != 1 || limited.Runs[0].Kind != ports.StatusRunUnknown {
		t.Fatal("bounded regional status runs", limited, err)
	}
	exact := read(scopePath, "from="+first.Add(time.Second).Format(time.RFC3339)+"&to="+first.Add(2*time.Second).Format(time.RFC3339))
	if len(exact.Buckets) != 1 || exact.Buckets[0].Min != 8 || exact.Buckets[0].Max != 8 {
		t.Fatalf("half-open boundary %+v", exact)
	}
	fractional := func(path string, lo, hi time.Time) chart {
		t.Helper()
		return read(path, url.Values{"from": {lo.Format(time.RFC3339Nano)}, "to": {hi.Format(time.RFC3339Nano)}}.Encode())
	}
	lo, hi := first.Add(time.Nanosecond), first.Add(time.Second+time.Nanosecond)
	part := fractional(overallPath, lo, hi)
	if part.Coverage == nil || part.Coverage.First == nil || !part.Coverage.First.Equal(lo) || part.Coverage.Last == nil || !part.Coverage.Last.Equal(hi) || len(part.Downtime) != 1 || !part.Downtime[0].Start.Equal(lo) || !part.Downtime[0].End.Equal(hi) {
		t.Fatalf("submicrosecond policy window %+v", part)
	}
	for _, path := range []string{scopePath, regionalPath} {
		part = fractional(path, first, first.Add(time.Nanosecond))
		if part.Coverage == nil || part.Coverage.First == nil || !part.Coverage.First.Equal(first) || part.Coverage.Last == nil || !part.Coverage.Last.Equal(first) || len(part.Buckets)+len(part.Downtime)+len(part.Unknown) != 0 {
			t.Fatalf("zero-ping healthy sample coverage %+v", part)
		}
		part = fractional(path, lo, hi)
		if len(part.Buckets) != 1 || part.Buckets[0].Min != 8 || part.Buckets[0].Max != 8 || len(part.Downtime) != 1 || !part.Downtime[0].Start.Equal(first.Add(time.Second)) {
			t.Fatalf("submicrosecond sample window %+v", part)
		}
	}
	for _, q := range []string{"from=2026-03-01T00:00:00Z", "to=2026-03-01T00:00:00Z", rangeQuery + "&hours=24", rangeQuery + "&from=", "from=2026-03-01T00:00:00&to=2026-03-01T01:00:00Z", "from=2026-03-01T00:00:00Z&to=2026-03-01T00:00:00Z", "from=2026-03-01T00:00:00Z&to=2026-04-01T00:00:00Z"} {
		for _, path := range []string{scopePath, regionalPath} {
			if got := get(path + "?" + q); got.Code != http.StatusBadRequest {
				t.Fatalf("invalid range %s returned %d", q, got.Code)
			}
		}
	}
}
