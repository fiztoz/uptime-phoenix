package repository_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

func statusSpan(interval domain.MonitorHealthInterval) string {
	return fmt.Sprintf("%s-%s status=%d", interval.From.UTC().Format("02 15:04:05.000000"), interval.To.UTC().Format("02 15:04:05.000000"), interval.Status)
}

// mergeStatusSpans is the obvious version of what the readers do in SQL order.
func mergeStatusSpans(intervals []domain.MonitorHealthInterval) []domain.MonitorHealthInterval {
	var out []domain.MonitorHealthInterval
	for _, interval := range intervals {
		if n := len(out); n > 0 && out[n-1].Status == interval.Status && out[n-1].To.Equal(interval.From) {
			out[n-1].To = interval.To
			continue
		}
		out = append(out, domain.MonitorHealthInterval{From: interval.From, To: interval.To, Status: interval.Status})
	}
	return out
}

func statusSpans(intervals []domain.MonitorHealthInterval) []string {
	out := make([]string, 0, len(intervals))
	for _, interval := range intervals {
		out = append(out, statusSpan(interval))
	}
	return out
}

func statusRows(rows []services.OverallHistoryRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Important {
			out = append(out, fmt.Sprintf("%s status=%d %s %+v", row.From.UTC().Format("02 15:04:05.000000"), row.Status, row.Reason, row.Failing))
		}
	}
	return out
}

func requireSameLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || got[i] != want[i] {
			t.Fatalf("%s: line %d of %d, want %d lines:\n got %v\nwant %v", what, i, len(got), len(want), got[min(i, len(got)):min(i+2, len(got))], want[min(i, len(want)):min(i+2, len(want))])
		}
	}
}

func healthCoverageLine(t *testing.T, coverage domain.HealthCoverage) string {
	t.Helper()
	line, err := json.Marshal(coverage)
	if err != nil {
		t.Fatal(err)
	}
	return string(line)
}

// settledMatchesRaw checks the storage answer by itself. The service reads raw
// samples around everything missing, which can hide a wrong span next to it.
func settledMatchesRaw(t *testing.T, r replayFixture, stage string, freshFor time.Duration, from, to time.Time, raw []domain.MonitorHealthInterval) {
	t.Helper()
	timeline, err := repository.NewRegionalCommitStore(r.f.db).ReadStatusTimeline(t.Context(), r.monitor, from, to, freshFor)
	if err != nil {
		t.Fatal(stage, err)
	}
	at, spans, missing := from, timeline.Spans, timeline.Missing
	for at.Before(to) {
		switch {
		case len(missing) > 0 && missing[0].From.Equal(at) && missing[0].To.After(at):
			at, missing = missing[0].To, missing[1:]
		case len(spans) > 0 && spans[0].From.Equal(at) && spans[0].To.After(at):
			span := spans[0]
			if !slices.ContainsFunc(raw, func(interval domain.MonitorHealthInterval) bool {
				return interval.Status == span.Status && !interval.From.After(span.From) && !interval.To.Before(span.To)
			}) {
				t.Fatalf("%s: stored %s is settled, but the samples say otherwise:\n%s", stage, statusSpan(span), strings.Join(statusSpans(raw), "\n"))
			}
			at, spans = span.To, spans[1:]
		default:
			t.Fatalf("%s: nothing covers %v", stage, at)
		}
	}
	if !at.Equal(to) || len(spans)+len(missing) != 0 {
		t.Fatalf("%s: timeline ends at %v with %d spans and %d windows left, want %v", stage, at, len(spans), len(missing), to)
	}
}

// The stored status has to say what reconstructing every raw sample says, also
// while samples that change the past are still queued. Otherwise a monitor's
// status changes would depend on how wide the requested window is.
func TestStoredStatusHistoryMatchesRawEvidence(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := oldHistoryFixture(t, engine)
			ctx := t.Context()
			random := rand.New(rand.NewPCG(3, 5))
			execHistory(t, r, "UPDATE monitors SET created_at = ?", r.at.Add(-2*time.Hour).UTC())

			// Twelve bursts of checks over 60 hours, with nothing in between.
			seq := int64(0)
			connections := repository.NewProbeConnectorStore(r.f.db)
			burst := func(startMinute int64, checks int, jitter int64) {
				t.Helper()
				// A session lasts a minute, and comparing takes longer than that on
				// a slow machine. Connect again, as a probe does.
				lease, err := connections.AcquireConnector(ctx, r.session.ProbeID, r.session.OwnerID)
				if err != nil {
					t.Fatal(err)
				}
				r.session.ConnectionGeneration = lease.Generation
				events := make([]domain.ProbeReplayEvent, 0, checks)
				for i := range int64(checks) {
					seq++
					status := domain.StatusUp
					if random.IntN(3) == 0 && i < int64(checks)-1 {
						status = domain.StatusDown
					}
					seconds := (startMinute + i) * 60
					if jitter > 0 && i%4 == 3 {
						seconds -= random.Int64N(jitter)
					}
					events = append(events, replayObservationAt(r, seq, seconds, status))
				}
				r.ingest(t, r.batch(events...))
			}
			for n := range int64(6) {
				burst(n*300, 10, 0)
			}
			second := cloneHistoryProbe(t, r, 2, 25)
			for n := range int64(6) {
				burst((n+6)*300, 10, 900)
			}
			// The second probe leaves, returns and leaves. One gap is recomputed too.
			execHistory(t, r, "UPDATE monitor_probe_assignment_history SET ended_at = ? WHERE probe_id = ?", r.at.Add(604*time.Minute+20*time.Second).UTC(), second)
			execHistory(t, r, "INSERT INTO monitor_probe_assignment_history (monitor_id, probe_id, generation, revision, health_policy, alert_delivery, started_at, ended_at) SELECT monitor_id, probe_id, 1, revision + 1, health_policy, alert_delivery, ?, ? FROM monitor_probe_assignment_history WHERE probe_id = ?", r.at.Add(1202*time.Minute).UTC(), r.at.Add(1700*time.Minute).UTC(), second)
			// A gap hides the three samples from fromSeq on, until the next one.
			gap := func(minute, fromSeq int) {
				t.Helper()
				at := r.at.Add(time.Duration(minute) * time.Minute).UTC()
				execHistory(t, r, "INSERT INTO probe_telemetry_gaps (probe_id, stream_id, from_seq, through_seq, reason, observed_from, observed_through, affected_monitor_ids, received_at, recompute_pending, recompute_monitor_id, recompute_bucket) VALUES (?, ?, ?, ?, 'retention', ?, ?, '[]', ?, ?, 0, ?)",
					r.session.ProbeID, r.session.StreamID, fromSeq, fromSeq+2, at, at.Add(3*time.Minute), at, true, at)
			}
			gap(2102, 73)

			access := allowAllMonitors{}
			health := services.NewMonitorHealthService(newEngineMonitorRepo(r.f), r.f.assignments, r.f.commits, access)
			health.SetProjections(r.f.projections)
			reader := services.NewMonitorRegionalService(health, r.f.registry)
			store := repository.NewRegionalCommitStore(r.f.db)
			worker := services.NewProbeHistoryService(store)

			monitor, err := newEngineMonitorRepo(r.f).GetByID(ctx, r.monitor)
			if err != nil {
				t.Fatal(err)
			}
			freshFor, err := services.RegionalFreshnessWindow(monitor.Interval, monitor.RetryInterval, monitor.Timeout)
			if err != nil {
				t.Fatal(err)
			}

			compare := func(stage string) {
				t.Helper()
				for n := range 8 {
					from := r.at.Add(time.Duration(random.IntN(30*3600)-3600) * time.Second)
					to := from.Add(24*time.Hour + time.Duration(1+random.IntN(40*3600))*time.Second)
					if n == 0 { // everything that is queued
						from, to = r.at, r.at.Add(66*time.Hour)
					}
					raw, err := reader.OverallHistory(ctx, 1, r.monitor, from, to)
					if err != nil {
						t.Fatal(stage, err)
					}
					settledMatchesRaw(t, r, stage, freshFor, from, to, mergeStatusSpans(raw.Intervals))
					want := statusRows(raw.Rows)
					for _, limit := range []int{500, 7, 0} {
						got, err := reader.OverallStatusHistory(ctx, 1, r.monitor, from, to, limit)
						if err != nil {
							t.Fatal(stage, err)
						}
						what := fmt.Sprintf("%s, limit %d, %s to %s", stage, limit, from.Format(time.RFC3339), to.Format(time.RFC3339))
						requireSameLines(t, what+": intervals", statusSpans(mergeStatusSpans(got.Intervals)), statusSpans(mergeStatusSpans(raw.Intervals)))
						requireSameLines(t, what+": changes", statusRows(got.Rows), want[max(0, len(want)-limit):])
					}
				}
				now := r.at.Add(66 * time.Hour)
				view, err := reader.HealthForPublication(ctx, r.monitor, 60, now)
				if err != nil {
					t.Fatal(stage, err)
				}
				full, err := health.History(ctx, 1, r.monitor, now.Add(-60*time.Hour), now)
				if err != nil {
					t.Fatal(stage, err)
				}
				coverage, err := services.CalculateHealthCoverage(full.Durations)
				if err != nil {
					t.Fatal(stage, err)
				}
				if got, want := healthCoverageLine(t, view.Coverage), healthCoverageLine(t, coverage); got != want {
					t.Fatalf("%s: coverage %s, want %s", stage, got, want)
				}
			}
			missing := func() (total time.Duration) {
				t.Helper()
				timeline, err := store.ReadStatusTimeline(ctx, r.monitor, r.at, r.at.Add(66*time.Hour), freshFor)
				if err != nil {
					t.Fatal(err)
				}
				for _, window := range timeline.Missing {
					total += window.To.Sub(window.From)
				}
				return total
			}

			// More work than drainHistory allows for.
			drain := func() {
				t.Helper()
				for range 30 {
					n, err := worker.ProcessBatch(ctx, time.Now().UTC(), 1000)
					if err != nil {
						t.Fatal(err)
					}
					if n == 0 {
						return
					}
				}
				t.Fatal("history work did not finish")
			}

			compare("nothing stored")
			nothing := missing()
			drain()
			compare("all stored")
			settled := missing()
			if nothing != 66*time.Hour || settled > nothing-time.Hour {
				t.Fatalf("missing %v before and %v after storing: the stored rows are not used", nothing, settled)
			}

			// Neither of these says which stored minutes it changes: the range of a
			// stepped clock below covers nearly all of them.
			gap(902, 33)
			// The second probe was down and the first up when this burst ended. A
			// sample that arrives late says the second was up as well. Only its own
			// minute is queued, but it also counts in the minutes after it.
			late := r.at.Add(1509*time.Minute + 30*time.Second).UTC()
			execHistory(t, r, "INSERT INTO probe_observations (monitor_id, probe_id, assignment_generation, stream_id, seq, config_revision, status, raw_status, down_count, ping, message, observed_at, received_at) VALUES (?, ?, 1, '44444444-4444-4444-8444-000000000002', 5000, 1, ?, ?, 0, 20, 'late', ?, ?)",
				r.monitor, second, domain.StatusUp, domain.StatusUp, late, late)
			for _, bucket := range domain.DirtyBucketsForObservation(domain.RegionalObservation{MonitorID: r.monitor, ProbeID: second, ObservedAt: late}) {
				execHistory(t, r, "DELETE FROM probe_dirty_buckets WHERE monitor_id = ? AND probe_id = ? AND resolution = ? AND bucket = ?", bucket.MonitorID, bucket.ProbeID, bucket.Resolution, bucket.Bucket.UTC())
				execHistory(t, r, "INSERT INTO probe_dirty_buckets (monitor_id, probe_id, resolution, bucket, revision) VALUES (?, ?, ?, ?, 'late')", bucket.MonitorID, bucket.ProbeID, bucket.Resolution, bucket.Bucket.UTC())
			}
			compare("gap and late sample queued")
			drain()
			compare("gap and late sample stored")

			// Later checks with earlier clocks change stored minutes.
			burst(3600, 6, 0)
			burst(1804, 6, 600)
			burst(303, 6, 0)
			if queued := missing(); queued <= settled {
				t.Fatalf("missing %v with queued work, %v without", queued, settled)
			}
			compare("work queued")
			for i := range 4 {
				if _, err := worker.ProcessBatch(ctx, time.Now().UTC(), 60); err != nil {
					t.Fatal(err)
				}
				compare(fmt.Sprintf("work partly done %d", i))
			}
			drain()
			compare("work done")
		})
	}
}

// copyHistoryMonitor adds n monitors like the fixture's and returns their ids.
func copyHistoryMonitor(t *testing.T, r replayFixture, n int) []int64 {
	t.Helper()
	monitors := newEngineMonitorRepo(r.f)
	original, err := monitors.GetByID(t.Context(), r.monitor)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, n)
	for i := range n {
		copied := *original
		copied.ID, copied.UserID, copied.Name = 0, r.f.user(t), fmt.Sprintf("history %d", i)
		if err := monitors.Create(t.Context(), &copied); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, copied.ID)
	}
	return ids
}

// Each reader finds the one earlier interval that reaches into its window with a
// seek. They must return what filtering every row returns.
func TestHealthHistoryReadersMatchFullScan(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := oldHistoryFixture(t, engine)
			ctx := t.Context()
			random := rand.New(rand.NewPCG(17, 19))
			ids := append(copyHistoryMonitor(t, r, 2), r.monitor)
			all := make(map[int64][]domain.MonitorHealthInterval)
			const minutes = 400
			for _, id := range ids {
				for minute := random.IntN(30); minute < minutes; {
					length := 1
					if random.IntN(12) == 0 {
						length = 1 + random.IntN(90)
					}
					interval := domain.MonitorHealthInterval{
						From: r.at.Add(time.Duration(minute) * time.Minute), To: r.at.Add(time.Duration(minute+length) * time.Minute),
						Status: []domain.Status{domain.StatusUp, domain.StatusUp, domain.StatusDown, domain.StatusPending}[random.IntN(4)],
						Policy: domain.HealthPolicyAnyDown, Cause: domain.HealthHistoryCauseRegional, Reason: fmt.Sprint("minute ", minute),
					}
					if err := r.f.projections.ReplaceHealthHistory(ctx, id, interval.From, interval.To, []domain.MonitorHealthInterval{interval}); err != nil {
						t.Fatal(err)
					}
					all[id] = append(all[id], interval)
					minute += length
					if random.IntN(15) == 0 {
						minute += random.IntN(40)
					}
				}
				// The newest interval of a monitor may still be open.
				last := &all[id][len(all[id])-1]
				last.To = time.Time{}
				execHistory(t, r, "UPDATE monitor_health_history SET ended_at = NULL WHERE monitor_id = ? AND started_at = ?", id, last.From.UTC())
			}
			store := repository.NewRegionalCommitStore(r.f.db)
			for n := range 60 {
				from := r.at.Add(time.Duration(random.IntN((minutes+60)*60)-1200) * time.Second)
				to := from.Add(time.Duration(1+random.IntN(150*60)) * time.Second)
				if n%4 == 0 {
					from, to = from.Truncate(time.Minute), to.Truncate(time.Minute).Add(time.Minute)
				}
				many, err := r.f.projections.ListHealthHistoryForMonitors(ctx, append([]int64{0, 999999}, ids...), from, to)
				if err != nil {
					t.Fatal(err)
				}
				if len(many) > len(ids) {
					t.Fatalf("history of %d monitors, want at most %d", len(many), len(ids))
				}
				for _, id := range ids {
					what := fmt.Sprintf("monitor %d, %s to %s", id, from.Format("15:04:05"), to.Format("15:04:05"))
					var overlapping, clipped []domain.MonitorHealthInterval
					for _, interval := range all[id] {
						if !interval.From.Before(to) || (!interval.To.IsZero() && !interval.To.After(from)) {
							continue
						}
						overlapping = append(overlapping, interval)
						if interval.From.Before(from) {
							interval.From = from
						}
						if interval.To.IsZero() || interval.To.After(to) {
							interval.To = to
						}
						clipped = append(clipped, interval)
					}
					describe := func(intervals []domain.MonitorHealthInterval) []string {
						out := statusSpans(intervals)
						for i := range out {
							out[i] += " " + intervals[i].Reason
						}
						return out
					}
					requireSameLines(t, what+": many", statusSpans(many[id]), statusSpans(mergeStatusSpans(overlapping)))
					one, err := r.f.projections.ListHealthHistory(ctx, id, from, to)
					if err != nil {
						t.Fatal(err)
					}
					requireSameLines(t, what+": one", describe(one), describe(clipped))
					recent, err := store.RecentPolicyHistory(ctx, id, from, to, 9)
					if err != nil {
						t.Fatal(err)
					}
					newest := mergeStatusSpans(clipped)
					slices.Reverse(newest)
					requireSameLines(t, what+": recent", statusSpans(recent), statusSpans(newest[:min(9, len(newest))]))
					chart, err := store.AbsoluteOverallChart(ctx, id, from, to, 500)
					if err != nil {
						t.Fatal(err)
					}
					if (chart.FirstAt == nil) != (len(clipped) == 0) {
						t.Fatalf("%s: chart starts at %v with %d intervals", what, chart.FirstAt, len(clipped))
					}
					if len(clipped) > 0 && (!chart.FirstAt.Equal(clipped[0].From) || !chart.LastAt.Equal(clipped[len(clipped)-1].To)) {
						t.Fatalf("%s: chart covers %v to %v, want %v to %v", what, chart.FirstAt, chart.LastAt, clipped[0].From, clipped[len(clipped)-1].To)
					}
				}
			}
		})
	}
}

// A page that shows an hour, or only the status, must not read the rest.
func TestHealthHistoryReadsBoundedMariaDB(t *testing.T) {
	r := oldHistoryFixture(t, "mariadb")
	const stored, window = 3000, 120
	ids := append(copyHistoryMonitor(t, r, 2), r.monitor)
	for _, id := range ids {
		execHistory(t, r, `INSERT INTO monitor_health_history (monitor_id,started_at,ended_at,status,reason,cause,policy_revision,health_policy,projection_version,assigned_count,up_count,down_count,pending_count,unknown_count,maintenance_count,paused_count)
			SELECT ?, ? + INTERVAL seq-1 MINUTE, ? + INTERVAL seq MINUTE, 1, '', 'regional', 1, 'any_down', 0, 1, 1, 0, 0, 0, 0, 0 FROM seq_1_to_3000`, id, r.at.UTC(), r.at.UTC())
	}
	execHistory(t, r, "ANALYZE TABLE monitor_health_history")
	from := r.at.Add((stored - 2*window) * time.Minute)
	to := from.Add(window * time.Minute)
	store := repository.NewRegionalCommitStore(r.f.db)
	hook := new(historySelectHook)
	attachInPlaceQueryHook(r.f.db, hook)
	for _, tc := range []struct {
		name      string
		monitors  int
		indexOnly bool
		read      func() error
	}{
		{"status timeline", 1, true, func() error {
			_, err := store.ReadStatusTimeline(t.Context(), r.monitor, from, to, time.Minute)
			return err
		}},
		{"many monitors", len(ids), true, func() error {
			_, err := store.ListHealthHistoryForMonitors(t.Context(), ids, from, to)
			return err
		}},
		{"chart", 1, true, func() error {
			_, err := store.AbsoluteOverallChart(t.Context(), r.monitor, from, to, 100)
			return err
		}},
		// The limit is above what the window holds, so only a bound stops it.
		{"recent intervals", 1, true, func() error {
			_, err := store.RecentPolicyHistory(t.Context(), r.monitor, from, to, 500)
			return err
		}},
		{"one monitor", 1, false, func() error {
			_, err := store.ListHealthHistory(t.Context(), r.monitor, from, to)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook.mu.Lock()
			hook.queries = nil
			hook.mu.Unlock()
			if err := tc.read(); err != nil {
				t.Fatal(err)
			}
			hook.mu.Lock()
			queries := slices.Clone(hook.queries)
			hook.mu.Unlock()
			if len(queries) == 0 {
				t.Fatal("no read of the history observed")
			}
			most, limit := 0.0, float64(tc.monitors*window+2)
			for _, query := range queries {
				for _, read := range historyTableReads(t, r, query) {
					if strings.HasPrefix(read.table, "<") {
						continue
					}
					most = max(most, read.rows)
					if read.rows > limit {
						t.Errorf("%s read %v of %d rows, want at most %v: %s", read.table, read.rows, tc.monitors*stored, limit, query)
					}
					if tc.indexOnly && !read.indexOnly && read.rows > float64(2*tc.monitors) {
						t.Errorf("%s fetched %v rows to learn the status: %s", read.table, read.rows, query)
					}
				}
			}
			if most < window {
				t.Fatalf("largest read was %v rows, want the window of %d", most, window)
			}
		})
	}
}
