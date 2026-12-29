package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type healthHistoryRow struct {
	StartedAt      time.Time
	EndedAt        time.Time
	Status         domain.Status
	Reason         string
	Cause          string
	PolicyRevision int64
	AssignedCount  int
	UpCount        int
	DownCount      int
	UnknownCount   int
}

func (h healthHistoryRow) String() string {
	return fmt.Sprintf("%s-%s status=%d %s/%s rev=%d %d/%d/%d/%d", h.StartedAt.UTC().Format("15:04:05.000000"), h.EndedAt.UTC().Format("15:04:05.000000"),
		h.Status, h.Reason, h.Cause, h.PolicyRevision, h.AssignedCount, h.UpCount, h.DownCount, h.UnknownCount)
}

func healthHistoryRows(t *testing.T, r replayFixture) []string {
	t.Helper()
	var rows []healthHistoryRow
	if err := r.f.db.NewSelect().Table("monitor_health_history").
		Column("started_at", "ended_at", "status", "reason", "cause", "policy_revision", "assigned_count", "up_count", "down_count", "unknown_count").
		Where("monitor_id = ?", r.monitor).Order("started_at ASC", "id ASC").Scan(t.Context(), &rows); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.String())
	}
	return out
}

func execHistory(t *testing.T, r replayFixture, query string, args ...any) {
	t.Helper()
	if _, err := r.f.db.NewRaw(query, args...).Exec(t.Context()); err != nil {
		t.Fatal(query, err)
	}
}

func queueOverallMinutes(t *testing.T, r replayFixture, minutes []int) {
	t.Helper()
	execHistory(t, r, "DELETE FROM probe_dirty_buckets")
	rows := make([]historyQueueRow, 0, len(minutes))
	for _, minute := range minutes {
		rows = append(rows, historyQueueRow{MonitorID: r.monitor, ProbeID: domain.LocalProbeID, Resolution: "overall", Bucket: r.at.Add(time.Duration(minute) * time.Minute)})
	}
	if _, err := r.f.db.NewInsert().Model(&rows).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Sharing one evidence read between queued minutes must write the rows that
// projecting every minute on its own writes. The fixture has what makes a
// minute depend on evidence outside it: a jumping clock, a restarted stream, a
// gap, and a probe that leaves and returns. Seeds are compared with the ranking
// query, because both projections share the bounded seed read.
func TestProbeHistoryRunsMatchSingleMinutes(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := oldHistoryFixture(t, engine)
			const minutes = 150
			random := rand.New(rand.NewPCG(7, 11))
			events := make([]domain.ProbeReplayEvent, 0, minutes)
			for i := int64(1); i <= minutes; i++ {
				status := domain.StatusUp
				if random.IntN(4) == 0 {
					status = domain.StatusDown
				}
				events = append(events, replayObservationAt(r, i, (i-1)*60, status))
			}
			for start := 0; start < minutes; start += 50 {
				r.ingest(t, r.batch(events[start:start+50]...))
			}
			second := cloneHistoryProbe(t, r, 2, 60)
			execHistory(t, r, "UPDATE probe_observations SET stream_id = '44444444-4444-4444-8444-0000000000aa' WHERE probe_id = ? AND seq > 70", second)
			// Every fifth sample of either probe is stamped up to 25 minutes off.
			for _, probeID := range []string{r.session.ProbeID, second} {
				for seq := int64(3); seq <= minutes; seq += 5 {
					at := r.at.Add(time.Duration(seq-1)*time.Minute + time.Duration(random.IntN(3000)-1500)*time.Second)
					execHistory(t, r, "UPDATE probe_observations SET observed_at = ? WHERE probe_id = ? AND seq = ?", at.UTC(), probeID, seq)
				}
			}
			execHistory(t, r, "UPDATE monitor_probe_assignment_history SET ended_at = ? WHERE probe_id = ?", r.at.Add(80*time.Minute+20*time.Second).UTC(), second)
			execHistory(t, r, "INSERT INTO monitor_probe_assignment_history (monitor_id, probe_id, generation, revision, health_policy, alert_delivery, started_at) SELECT monitor_id, probe_id, 1, revision + 1, health_policy, alert_delivery, ? FROM monitor_probe_assignment_history WHERE probe_id = ?", r.at.Add(101*time.Minute).UTC(), second)
			gap := r.at.Add(40 * time.Minute).UTC()
			execHistory(t, r, "INSERT INTO probe_telemetry_gaps (probe_id, stream_id, from_seq, through_seq, reason, observed_from, observed_through, affected_monitor_ids, received_at, recompute_pending, recompute_monitor_id, recompute_bucket) VALUES (?, ?, 41, 44, 'retention', ?, ?, '[]', ?, ?, 0, ?)",
				r.session.ProbeID, r.session.StreamID, gap, gap.Add(3*time.Minute), gap, false, gap)

			store := repository.NewRegionalCommitStore(r.f.db)
			service := services.NewProbeHistoryService(store)
			var want []string
			steppedBack := 0
			queued := make([]int, 0, minutes)
			for minute := range minutes {
				if minute == 90 { // not queued: the run has to stop here
					continue
				}
				queued = append(queued, minute)
				from := r.at.Add(time.Duration(minute) * time.Minute).UTC()
				evidence, err := store.ReadHistoryEvidence(t.Context(), r.monitor, from, from.Add(time.Minute), service)
				if err != nil {
					t.Fatal(err)
				}
				lookback := from.Add(-evidence.FreshFor)
				var ranked, seeds []int64
				if minute < 80 || minute > 101 { // both probes assigned
					if err := r.f.db.NewRaw(legacySeedQuery, r.monitor, lookback, bun.List([]string{r.session.ProbeID, second}), bun.List([]int64{1})).Scan(t.Context(), &ranked); err != nil {
						t.Fatal(err)
					}
					newest := make(map[string]domain.RegionalObservation)
					for _, obs := range evidence.Observations {
						if obs.ObservedAt.Before(lookback) {
							seeds = append(seeds, obs.ID)
							newest[obs.StreamID] = obs
						}
					}
					slices.Sort(ranked)
					slices.Sort(seeds)
					if !slices.Equal(ranked, seeds) {
						t.Fatalf("minute %d: seeds %v, ranking query %v", minute, seeds, ranked)
					}
					for _, seed := range newest {
						later, err := r.f.db.NewSelect().Table("probe_observations").Where("stream_id = ? AND seq < ? AND observed_at > ? AND observed_at < ?", seed.StreamID, seed.Seq, seed.ObservedAt.UTC(), lookback).Count(t.Context())
						if err != nil {
							t.Fatal(err)
						}
						if later > 0 {
							steppedBack++
						}
					}
				}
				projected, err := service.ProjectHistory(t.Context(), domain.ProbeHistoryWork{Bucket: domain.DirtyBucket{MonitorID: r.monitor, ProbeID: domain.LocalProbeID, Resolution: "overall", Bucket: from}, Evidence: evidence})
				if err != nil {
					t.Fatal(err)
				}
				for _, iv := range projected.Overall {
					want = append(want, healthHistoryRow{iv.From, iv.To, iv.Status, iv.Reason, iv.Cause, iv.PolicyRevision, iv.Counts.Assigned, iv.Counts.Up, iv.Counts.Down, iv.Counts.Unknown}.String())
				}
			}
			if steppedBack < 10 {
				t.Fatalf("fixture has only %d seeds behind a stepped clock", steppedBack)
			}

			queueOverallMinutes(t, r, queued)
			processed, err := service.ProcessBatch(t.Context(), time.Now().UTC(), 100)
			if err != nil {
				t.Fatal(err)
			}
			// 0-59, 60-89, 91-149.
			if processed != 3 || replayCount(t, r.f, "probe_dirty_buckets") != 0 {
				t.Fatalf("processed %d runs, %d minutes left", processed, replayCount(t, r.f, "probe_dirty_buckets"))
			}
			got := healthHistoryRows(t, r)
			for i := range max(len(got), len(want)) {
				if i >= len(got) || i >= len(want) || got[i] != want[i] {
					t.Fatalf("row %d of %d/%d:\n got %v\nwant %v", i, len(got), len(want), got[min(i, len(got)):min(i+1, len(got))], want[min(i, len(want)):min(i+1, len(want))])
				}
			}
		})
	}
}

// Replacing windows of any size must leave what replacing whole minutes in a
// plain list leaves, also when an interval reaches far beyond the window.
func TestHealthHistoryReplacementMatchesMinuteList(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			r := oldHistoryFixture(t, engine)
			const minutes = 120
			random := rand.New(rand.NewPCG(3, 5))
			expected := make([]int, minutes) // 0 means no interval
			for step := range 120 {
				from := random.IntN(minutes)
				to := min(minutes, from+1+random.IntN(1+random.IntN(40)))
				var intervals []domain.MonitorHealthInterval
				for at := from; at < to; {
					end := min(to, at+1+random.IntN(30))
					down := random.IntN(9)
					if down > 0 { // the rest stays without history
						intervals = append(intervals, domain.MonitorHealthInterval{From: r.at.Add(time.Duration(at) * time.Minute), To: r.at.Add(time.Duration(end) * time.Minute), Status: domain.StatusDown, Policy: domain.HealthPolicyAnyDown, Counts: domain.ProbeHealthCounts{Assigned: down, Down: down}})
					}
					for ; at < end; at++ {
						expected[at] = down
					}
				}
				if err := r.f.projections.ReplaceHealthHistory(t.Context(), r.monitor, r.at.Add(time.Duration(from)*time.Minute), r.at.Add(time.Duration(to)*time.Minute), intervals); err != nil {
					t.Fatal(err)
				}
				rows, err := r.f.projections.ListHealthHistory(t.Context(), r.monitor, r.at.Add(-time.Hour), r.at.Add((minutes+60)*time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				got := make([]int, minutes)
				for _, row := range rows {
					for at := row.From; at.Before(row.To); at = at.Add(time.Minute) {
						minute := int(at.Sub(r.at) / time.Minute)
						if got[minute] != 0 {
							t.Fatalf("step %d: minute %d is covered twice", step, minute)
						}
						got[minute] = row.Counts.Down
					}
				}
				if !slices.Equal(got, expected) {
					t.Fatalf("step %d replaced [%d,%d):\n got %v\nwant %v", step, from, to, got, expected)
				}
			}
		})
	}
}

// Two hub workers can replace different minutes of one long interval. The one
// that waits must see the pieces the other put in place of that interval.
func TestHealthHistoryConcurrentReplacementMariaDB(t *testing.T) {
	r := oldHistoryFixture(t, "mariadb")
	const minutes = 40
	interval := func(from, to, down int) domain.MonitorHealthInterval {
		return domain.MonitorHealthInterval{From: r.at.Add(time.Duration(from) * time.Minute), To: r.at.Add(time.Duration(to) * time.Minute), Status: domain.StatusDown, Policy: domain.HealthPolicyAnyDown, Counts: domain.ProbeHealthCounts{Assigned: down, Down: down}}
	}
	for round := range 5 {
		whole := interval(0, minutes, 1000)
		if err := r.f.projections.ReplaceHealthHistory(t.Context(), r.monitor, whole.From, whole.To, []domain.MonitorHealthInterval{whole}); err != nil {
			t.Fatal(err)
		}
		var workers sync.WaitGroup
		failures := make(chan error, 8)
		for worker := range 8 {
			workers.Go(func() {
				for minute := worker; minute < minutes; minute += 8 {
					one := interval(minute, minute+1, minute+1)
					for {
						err := r.f.projections.ReplaceHealthHistory(t.Context(), r.monitor, one.From, one.To, []domain.MonitorHealthInterval{one})
						var conflict *mysql.MySQLError
						if errors.As(err, &conflict) && (conflict.Number == 1020 || conflict.Number == 1213) {
							continue // the history worker retries both as well
						}
						if err != nil {
							failures <- err
							return
						}
						break
					}
				}
			})
		}
		workers.Wait()
		close(failures)
		for err := range failures {
			t.Fatal(err)
		}
		rows, err := r.f.projections.ListHealthHistory(t.Context(), r.monitor, whole.From, whole.To)
		if err != nil || len(rows) != minutes {
			t.Fatalf("round %d: %d rows for %d minutes: %v", round, len(rows), minutes, err)
		}
		for minute, row := range rows {
			if row.Counts.Down != minute+1 || !row.From.Equal(r.at.Add(time.Duration(minute)*time.Minute)) {
				t.Fatalf("round %d minute %d: %+v", round, minute, row)
			}
		}
	}
}

type historySelectHook struct {
	mu      sync.Mutex
	queries []string
}

func (*historySelectHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *historySelectHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if strings.HasPrefix(event.Query, "SELECT") && (strings.Contains(event.Query, "probe_observations") || strings.Contains(event.Query, "monitor_health_history")) {
		h.mu.Lock()
		h.queries = append(h.queries, event.Query)
		h.mu.Unlock()
	}
}

type historyTableRead struct {
	table     string
	rows      float64
	indexOnly bool
}

// historyTableReads runs query under ANALYZE and returns what it read from each
// table in all loops together.
func historyTableReads(t *testing.T, r replayFixture, query string) []historyTableRead {
	t.Helper()
	var raw string
	if err := r.f.db.QueryRowContext(t.Context(), "ANALYZE FORMAT=JSON "+query).Scan(&raw); err != nil {
		t.Fatal(query, err)
	}
	var plan any
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatal(err)
	}
	var reads []historyTableRead
	var inspect func(any)
	inspect = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			if name, _ := value["table_name"].(string); name != "" {
				indexOnly, _ := value["using_index"].(bool)
				grouped, _ := value["using_index_for_group_by"].(bool)
				rows, _ := value["r_rows"].(float64)
				loops, _ := value["r_loops"].(float64)
				reads = append(reads, historyTableRead{table: name, rows: rows * loops, indexOnly: indexOnly || grouped})
			}
			for _, child := range value {
				inspect(child)
			}
		case []any:
			for _, child := range value {
				inspect(child)
			}
		}
	}
	inspect(plan)
	return reads
}

// Work on a window with a long history on both sides must not fetch that
// history. It did, so past some size every attempt hit the batch timeout and
// the queue stopped for good. ANALYZE reports the rows; time is machine-dependent.
func TestProbeHistoryOldWindowReadsBoundedMariaDB(t *testing.T) {
	r := oldHistoryFixture(t, "mariadb")
	const samples = 3000
	execHistory(t, r, `INSERT INTO probe_observations (monitor_id,probe_id,assignment_generation,stream_id,seq,config_revision,status,raw_status,down_count,ping,message,observed_at,received_at)
		SELECT ?, ?, 1, ?, seq, 1, 1, 1, 0, 20, 'ok', ? + INTERVAL seq-1 MINUTE, ? + INTERVAL seq-1 MINUTE FROM seq_1_to_3000`, r.monitor, r.session.ProbeID, r.session.StreamID, r.at.UTC(), r.at.UTC())
	execHistory(t, r, `INSERT INTO monitor_health_history (monitor_id,started_at,ended_at,status,reason,cause,policy_revision,health_policy,projection_version,assigned_count,up_count,down_count,pending_count,unknown_count,maintenance_count,paused_count)
		SELECT ?, ? + INTERVAL seq-1 MINUTE, ? + INTERVAL seq MINUTE, 1, '', 'regional', 1, 'any_down', 0, 1, 1, 0, 0, 0, 0, 0 FROM seq_1_to_3000`, r.monitor, r.at.UTC(), r.at.UTC())
	execHistory(t, r, "ANALYZE TABLE probe_observations, monitor_health_history")
	queueOverallMinutes(t, r, []int{samples / 2})

	hook := new(historySelectHook)
	attachInPlaceQueryHook(r.f.db, hook)
	store := repository.NewRegionalCommitStore(r.f.db)
	if n, err := store.ProcessHistoryWork(t.Context(), time.Now().UTC(), 1, services.NewProbeHistoryService(store)); err != nil || n != 1 {
		t.Fatal("process old overall minute", n, err)
	}
	hook.mu.Lock()
	queries := slices.Clone(hook.queries)
	hook.mu.Unlock()
	seen := map[string]bool{}
	for _, query := range queries {
		for _, read := range historyTableReads(t, r, query) {
			seen[read.table] = true
			// Reading only index entries is cheap; fetching rows is not.
			if read.rows > 20 && !read.indexOnly {
				t.Errorf("%s fetched %v rows of %d: %s", read.table, read.rows, samples, query)
			}
		}
	}
	if !seen["obs"] || !seen["hh"] || !seen["probe_observations"] {
		t.Fatalf("reads not observed: %v in %d queries", seen, len(queries))
	}
}

// A run can hold more evidence than one read may return, although each of its
// minutes fits. The queue must go on minute by minute instead of failing.
func TestProbeHistoryRunFallsBackToOneMinuteMariaDB(t *testing.T) {
	r := oldHistoryFixture(t, "mariadb")
	execHistory(t, r, `INSERT INTO probe_observations (monitor_id,probe_id,assignment_generation,stream_id,seq,config_revision,status,raw_status,down_count,ping,message,observed_at,received_at)
		SELECT ?, ?, 1, ?, seq, 1, 1, 1, 0, 20, 'ok', ? + INTERVAL seq*30 * 1000 MICROSECOND, ? FROM seq_1_to_110000`, r.monitor, r.session.ProbeID, r.session.StreamID, r.at.UTC(), r.at.UTC())
	minutes := make([]int, 55)
	for i := range minutes {
		minutes[i] = i
	}
	queueOverallMinutes(t, r, minutes)
	store := repository.NewRegionalCommitStore(r.f.db)
	if n, err := store.ProcessHistoryWork(t.Context(), time.Now().UTC(), 1, services.NewProbeHistoryService(store)); err != nil || n != 1 {
		t.Fatal("process crowded run", n, err)
	}
	if left := replayCount(t, r.f, "probe_dirty_buckets"); left != len(minutes)-1 {
		t.Fatalf("%d minutes left, want %d", left, len(minutes)-1)
	}
}
