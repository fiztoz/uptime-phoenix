package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

var _ ports.ProbeHistoryWorkRepository = (*RegionalCommitStore)(nil)

const maxHistoryEvidence = 100000

// maxHistoryRun bounds how many consecutive overall minutes of one monitor are
// projected from one evidence read. Finding the sample before a window costs
// more the older the window is, so a queue that is weeks behind has to share
// that read between minutes to catch up. A current queue has runs of one.
const maxHistoryRun = 60

// ReadHistoryEvidence loads the same sequence and gap evidence used by the
// background worker. Authorization belongs to the calling core service.
func (r *RegionalCommitStore) ReadHistoryEvidence(ctx context.Context, monitorID int64, from, to time.Time, projector ports.ProbeHistoryProjector) (domain.OverallHistoryInput, error) {
	var result domain.OverallHistoryInput
	if monitorID <= 0 || from.IsZero() || !from.Before(to) || projector == nil {
		return result, domain.ErrValidation
	}
	err := r.db.RunInTx(ctx, historyTxOptions(r.db), func(ctx context.Context, tx bun.Tx) error {
		var err error
		result, err = readHistoryEvidenceWindow(ctx, tx, monitorID, "", from.UTC(), to.UTC(), domain.DirtyResolutionOverall, projector)
		return err
	})
	return result, err
}

var errHistoryChanged = errors.New("historical evidence changed during projection")

// ProcessHistoryWork consumes bounded closed windows and resumes gap expansion.
// Re-marking creates a fresh source revision. An optimistic coherent read can only
// publish after a current row lock proves that revision is still unchanged.
func (r *RegionalCommitStore) ProcessHistoryWork(ctx context.Context, now time.Time, limit int, projector ports.ProbeHistoryProjector) (int, error) {
	if now.IsZero() || limit <= 0 || limit > 1000 || projector == nil {
		return 0, domain.ErrValidation
	}
	now = now.UTC()
	processed := 0
	for processed < limit {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		// Alternate bounded range expansion with projection so a long gap cannot
		// fill memory or starve already queued historical buckets.
		if processed == 0 || processed%8 == 0 {
			expanded, err := r.expandHistoryRanges(ctx, now, projector)
			if err != nil {
				return processed, err
			}
			if expanded {
				processed++
				if processed == limit {
					break
				}
			}
		}
		row, err := r.nextHistoryBucket(ctx, now)
		if errors.Is(err, sql.ErrNoRows) {
			return processed, nil
		}
		if err != nil {
			return processed, err
		}
		if row.Resolution == domain.DirtyResolution1h || row.Resolution == domain.DirtyResolution1d {
			expanded, err := r.expandHistoryRanges(ctx, now, projector)
			if err != nil {
				return processed, err
			}
			if expanded {
				processed++
				continue
			}
		}
		if err := r.recomputeHistoryWindow(ctx, now, row, projector); historyRevisionChanged(err) {
			return processed, nil
		} else if err != nil {
			return processed, err
		}
		processed++
	}
	return processed, nil
}

func (r *RegionalCommitStore) nextHistoryBucket(ctx context.Context, now time.Time) (probeDirtyBucketModel, error) {
	// Keep child-before-parent priority without sorting the entire backlog for
	// every item. Each equality/range lookup can stop at the first row in
	// idx_probe_dirty_resolution. Transactional dependency checks still decide
	// whether the selected work can commit when writers re-mark its children.
	// Overall depends on no queued resolution, so it goes last: a lagging
	// overall backlog must not hold back the few 1h/1d rollups (#196).
	for _, resolution := range []string{domain.DirtyResolution1m, domain.DirtyResolution1h, domain.DirtyResolution1d, domain.DirtyResolutionOverall} {
		var row probeDirtyBucketModel
		err := r.db.NewSelect().Model(&row).
			Where("resolution = ? AND bucket < ?", resolution, now.Truncate(historyBucketWidth(resolution))).
			Order("bucket ASC", "monitor_id ASC", "probe_id ASC").Limit(1).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		return row, err
	}
	return probeDirtyBucketModel{}, sql.ErrNoRows
}

func historyRevisionChanged(err error) bool {
	if errors.Is(err, errHistoryChanged) {
		return true
	}
	var conflict *mysql.MySQLError
	// MariaDB can reject the current locking read itself after a concurrent
	// source commit, before the explicit token comparison. RunInTx has already
	// rolled back; leave the work for a fresh coherent read on the next batch.
	return errors.As(err, &conflict) && (conflict.Number == 1020 || conflict.Number == 1213)
}

func historyTxOptions(db *bun.DB) *sql.TxOptions {
	if db.Dialect().Name() == dialect.MySQL {
		return &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	return nil
}

func dirtyIdentity(q *bun.SelectQuery, b probeDirtyBucketModel) *bun.SelectQuery {
	return q.Where("monitor_id = ? AND probe_id = ? AND resolution = ? AND bucket = ?", b.MonitorID, b.ProbeID, b.Resolution, b.Bucket.UTC())
}

func (r *RegionalCommitStore) recomputeHistoryWindow(ctx context.Context, now time.Time, candidate probeDirtyBucketModel, projector ports.ProbeHistoryProjector) error {
	return r.db.RunInTx(ctx, historyTxOptions(r.db), func(ctx context.Context, tx bun.Tx) error {
		if tx.Dialect().Name() != dialect.MySQL {
			// SQLite needs its writer lock before the coherent read, otherwise a
			// competing commit would make read-to-write promotion fail as SQLITE_BUSY.
			if _, err := tx.ExecContext(ctx, "UPDATE probe_dirty_buckets SET revision = revision WHERE monitor_id = ? AND probe_id = ? AND resolution = ? AND bucket = ?", candidate.MonitorID, candidate.ProbeID, candidate.Resolution, candidate.Bucket.UTC()); err != nil {
				return err
			}
		}
		var row probeDirtyBucketModel
		if err := dirtyIdentity(tx.NewSelect().Model(&row), candidate).Scan(ctx); errors.Is(err, sql.ErrNoRows) {
			return errHistoryChanged
		} else if err != nil {
			return err
		}
		// Queue ordering is only a hint: a source can re-mark a child between
		// selection and this transaction. Read dependencies in the same snapshot
		// as the token; later source commits are caught by the locked token check.
		if err := requireCleanHistoryChildren(ctx, tx, row); err != nil {
			return err
		}
		run := []probeDirtyBucketModel{row}
		if row.Resolution == domain.DirtyResolutionOverall {
			following, err := readFollowingHistoryMinutes(ctx, tx, now, row)
			if err != nil {
				return err
			}
			run = append(run, following...)
		}
		evidence, err := loadHistoryEvidence(ctx, tx, run, projector)
		if errors.Is(err, domain.ErrValidation) && len(run) > 1 {
			// Too much evidence for one read: a single minute may still fit.
			run = run[:1]
			evidence, err = loadHistoryEvidence(ctx, tx, run, projector)
		}
		if err != nil {
			return err
		}
		children, err := readHistoryChildren(ctx, tx, row)
		if err != nil {
			return err
		}
		var result domain.ProbeHistoryProjection
		for _, minute := range run {
			in := evidence
			if len(run) > 1 {
				in = historyMinuteEvidence(evidence, minute.Bucket.UTC())
			}
			projected, err := projector.ProjectHistory(ctx, domain.ProbeHistoryWork{Bucket: minute.bucket(), Evidence: in, Children: children})
			if err != nil {
				return err
			}
			result.Regional = projected.Regional
			result.Overall = append(result.Overall, projected.Overall...)
		}
		if tx.Dialect().Name() == dialect.MySQL {
			// Replay owns the registration before marking dirty buckets. Match that
			// order before the commit guard: carry-forward inserts otherwise request
			// an FK shared lock after owning the dirty row, creating a lock cycle.
			// Keep the coherent read optimistic; the current revision check below
			// still rejects any source commit that happened during projection.
			var probeID string
			if err := tx.NewRaw("SELECT id FROM probes WHERE id = ? LOCK IN SHARE MODE", row.ProbeID).Scan(ctx, &probeID); errors.Is(err, sql.ErrNoRows) {
				return errHistoryChanged
			} else if err != nil {
				return err
			}
		}
		// Whole primary keys lock these rows only, in the order writers mark
		// them. A range would also lock the gap where the next minute goes.
		buckets := make([]time.Time, 0, len(run))
		for _, minute := range run {
			buckets = append(buckets, minute.Bucket.UTC())
		}
		var current []probeDirtyBucketModel
		q := tx.NewSelect().Model(&current).Where("monitor_id = ? AND probe_id = ? AND resolution = ?", row.MonitorID, row.ProbeID, row.Resolution).
			Where("bucket IN (?)", bun.List(buckets)).Order("bucket ASC")
		if tx.Dialect().Name() == dialect.MySQL {
			q = q.For("UPDATE")
		}
		if err := q.Scan(ctx); err != nil {
			return err
		}
		if !slices.EqualFunc(current, run, func(a, b probeDirtyBucketModel) bool {
			return a.Revision == b.Revision && a.Bucket.Equal(b.Bucket)
		}) {
			return errHistoryChanged
		}
		if row.Resolution == domain.DirtyResolutionOverall {
			if result.Regional != nil {
				return domain.ErrValidation
			}
			if err := replaceHistoryWindowTx(ctx, tx, row.MonitorID, evidence.From, evidence.To, result.Overall); err != nil {
				return err
			}
		} else {
			if result.Regional == nil || len(result.Overall) != 0 {
				return domain.ErrValidation
			}
			if err := saveHistoryAggregate(ctx, tx, row, *result.Regional); err != nil {
				return err
			}
		}
		if row.Resolution == domain.DirtyResolution1m {
			// Carry-forward/freshness also changes subsequent minutes, even when no
			// next check arrives. Each step is durable and bounded by one minute.
			for _, obs := range evidence.Observations {
				if obs.ProbeID == row.ProbeID && obs.ObservedAt.Add(evidence.FreshFor).After(evidence.To) {
					next := domain.RegionalObservation{MonitorID: row.MonitorID, ProbeID: row.ProbeID, ObservedAt: evidence.To}
					if err := markDirtyTx(ctx, tx, domain.DirtyBucketsForObservation(next)); err != nil {
						return err
					}
					break
				}
			}
		}
		// Last write: a fault here must roll back aggregate/history replacement too.
		// The revisions of these rows were checked under their locks above.
		_, err = tx.NewDelete().Model((*probeDirtyBucketModel)(nil)).Where("monitor_id = ? AND probe_id = ? AND resolution = ?", row.MonitorID, row.ProbeID, row.Resolution).
			Where("bucket IN (?)", bun.List(buckets)).Exec(ctx)
		return err
	})
}

// readFollowingHistoryMinutes returns the queued closed minutes that directly
// follow row, up to the run limit. The first missing minute ends the run.
func readFollowingHistoryMinutes(ctx context.Context, tx bun.Tx, now time.Time, row probeDirtyBucketModel) ([]probeDirtyBucketModel, error) {
	width := historyBucketWidth(row.Resolution)
	end := row.Bucket.UTC().Add(maxHistoryRun * width)
	if closed := now.Truncate(width); closed.Before(end) {
		end = closed
	}
	var queued []probeDirtyBucketModel
	if err := tx.NewSelect().Model(&queued).Where("monitor_id = ? AND probe_id = ? AND resolution = ? AND bucket > ? AND bucket < ?", row.MonitorID, row.ProbeID, row.Resolution, row.Bucket.UTC(), end).
		Order("bucket ASC").Limit(maxHistoryRun - 1).Scan(ctx); err != nil {
		return nil, err
	}
	next := row.Bucket.UTC().Add(width)
	for i, minute := range queued {
		if !minute.Bucket.Equal(next) {
			return queued[:i], nil
		}
		next = next.Add(width)
	}
	return queued, nil
}

// historyMinuteEvidence narrows the evidence of a run to one of its minutes. It
// selects what readHistoryEvidenceWindow reads for that minute alone, so sharing
// a read cannot change the projected result.
func historyMinuteEvidence(run domain.OverallHistoryInput, from time.Time) domain.OverallHistoryInput {
	in := run
	in.From, in.To = from, from.Add(time.Minute)
	in.Assignments, in.Observations, in.Gaps = nil, nil, nil
	probes, generations := make(map[string]bool), make(map[int64]bool)
	for _, a := range run.Assignments {
		if a.From.Before(in.To) && (a.To.IsZero() || a.To.After(in.From)) {
			in.Assignments = append(in.Assignments, a)
			probes[a.ProbeID], generations[a.Generation] = true, true
		}
	}
	type stream struct {
		probeID    string
		generation int64
		streamID   string
	}
	lookback := in.From.Add(-in.FreshFor)
	seeds := make(map[stream]domain.RegionalObservation)
	for _, o := range run.Observations {
		switch {
		case !probes[o.ProbeID] || !generations[o.AssignmentGeneration] || !o.ObservedAt.Before(in.To):
		case o.ObservedAt.Before(lookback):
			key := stream{o.ProbeID, o.AssignmentGeneration, o.StreamID}
			if seed, ok := seeds[key]; !ok || o.Seq > seed.Seq || o.Seq == seed.Seq && o.ID > seed.ID {
				seeds[key] = o
			}
		default:
			in.Observations = append(in.Observations, o)
		}
	}
	for _, seed := range seeds {
		in.Observations = append(in.Observations, seed)
	}
	for _, gap := range run.Gaps {
		if len(in.Assignments) > 0 && gap.From.Before(in.To) {
			in.Gaps = append(in.Gaps, gap)
		}
	}
	return in
}

func requireCleanHistoryChildren(ctx context.Context, tx bun.Tx, row probeDirtyBucketModel) error {
	var resolutions []string
	switch row.Resolution {
	case domain.DirtyResolution1h:
		resolutions = []string{domain.DirtyResolution1m}
	case domain.DirtyResolution1d:
		resolutions = []string{domain.DirtyResolution1m, domain.DirtyResolution1h}
	default:
		return nil
	}
	dirty, err := tx.NewSelect().Model((*probeDirtyBucketModel)(nil)).
		Where("monitor_id = ? AND probe_id = ? AND bucket >= ? AND bucket < ?", row.MonitorID, row.ProbeID, row.Bucket.UTC(), row.Bucket.UTC().Add(historyBucketWidth(row.Resolution))).
		Where("resolution IN (?)", bun.List(resolutions)).Exists(ctx)
	if err != nil {
		return err
	}
	if dirty {
		return errHistoryChanged
	}
	return nil
}

func historyBucketWidth(resolution string) time.Duration {
	switch resolution {
	case domain.DirtyResolution1m, domain.DirtyResolutionOverall:
		return time.Minute
	case domain.DirtyResolution1h:
		return time.Hour
	case domain.DirtyResolution1d:
		return 24 * time.Hour
	default:
		return 0
	}
}

// loadHistoryEvidence reads the evidence from the first through the last bucket
// of a run. Only overall runs have more than one.
func loadHistoryEvidence(ctx context.Context, tx bun.Tx, run []probeDirtyBucketModel, projector ports.ProbeHistoryProjector) (domain.OverallHistoryInput, error) {
	row, last := run[0], run[len(run)-1]
	// A regional rollup is evaluated against its own probe's assignments only,
	// and the other probes' samples and gaps cannot change it. Reading them
	// multiplied each item's cost by the monitor's probe count (#196).
	evidenceProbe := ""
	if row.Resolution == domain.DirtyResolution1m {
		evidenceProbe = row.ProbeID
	}
	return readHistoryEvidenceWindow(ctx, tx, row.MonitorID, evidenceProbe, row.Bucket.UTC(), last.Bucket.UTC().Add(historyBucketWidth(row.Resolution)), row.Resolution, projector)
}

// readHistoryEvidenceWindow loads assignments for the whole monitor. A non-empty
// probeID limits observations, seeds and gaps to that probe.
func readHistoryEvidenceWindow(ctx context.Context, tx bun.Tx, monitorID int64, probeID string, from, to time.Time, resolution string, projector ports.ProbeHistoryProjector) (domain.OverallHistoryInput, error) {
	in := domain.OverallHistoryInput{MonitorID: monitorID, From: from, To: to}
	var monitor MonitorModel
	if err := tx.NewSelect().Model(&monitor).Where("id = ?", monitorID).Scan(ctx); err != nil {
		return in, err
	}
	fresh, err := projector.HistoryFreshness(*monitor.ToDomain())
	if err != nil {
		return in, err
	}
	in.FreshFor = fresh
	in.Paused = !monitor.Active
	var assignments []probeAssignmentHistoryModel
	if err := tx.NewSelect().Model(&assignments).Where("monitor_id = ? AND started_at < ? AND (ended_at IS NULL OR ended_at > ?)", monitorID, in.To, in.From).Order("started_at ASC", "id ASC").Limit(10001).Scan(ctx); err != nil {
		return in, err
	}
	if len(assignments) > 10000 {
		return in, domain.ErrValidation
	}
	for _, a := range assignments {
		interval := domain.AssignmentInterval{ProbeID: a.ProbeID, Generation: a.Generation, Revision: a.Revision, Policy: a.HealthPolicy, From: a.StartedAt.UTC()}
		if a.EndedAt != nil {
			interval.To = a.EndedAt.UTC()
		}
		in.Assignments = append(in.Assignments, interval)
	}
	if resolution == domain.DirtyResolution1h || resolution == domain.DirtyResolution1d {
		return in, nil
	}
	if len(assignments) == 0 {
		return in, nil
	}
	probeSet, generationSet := make(map[string]bool), make(map[int64]bool)
	for _, a := range assignments {
		if probeID != "" && a.ProbeID != probeID {
			continue
		}
		probeSet[a.ProbeID] = true
		generationSet[a.Generation] = true
	}
	if len(probeSet) == 0 {
		return in, nil
	}
	probeIDs := make([]string, 0, len(probeSet))
	generations := make([]int64, 0, len(generationSet))
	for id := range probeSet {
		probeIDs = append(probeIDs, id)
	}
	for generation := range generationSet {
		generations = append(generations, generation)
	}
	slices.Sort(probeIDs)
	slices.Sort(generations)
	var observations []probeObservationModel
	lookback := in.From.Add(-fresh)
	if err := tx.NewSelect().Model(&observations).Where("monitor_id = ? AND observed_at >= ? AND observed_at < ?", monitorID, lookback, in.To).Where("probe_id IN (?) AND assignment_generation IN (?)", bun.List(probeIDs), bun.List(generations)).Order("observed_at ASC", "id ASC").Limit(maxHistoryEvidence + 1).Scan(ctx); err != nil {
		return in, err
	}
	if len(observations) > maxHistoryEvidence {
		return in, domain.ErrValidation
	}
	// Retain the sequence-leading old sample as a seed. After a backward clock,
	// an older sequence with a later timestamp must not regain authority merely
	// because the actual later sequence has become stale outside the lookback.
	seeds, err := readHistorySeeds(ctx, tx, monitorID, probeIDs, generations, lookback)
	if err != nil {
		return in, err
	}
	if len(seeds) > 10000 {
		return in, domain.ErrValidation
	}
	for _, o := range append(seeds, observations...) {
		in.Observations = append(in.Observations, o.observation())
	}
	gaps, err := readHistoryGaps(ctx, tx, monitorID, in.To)
	if err != nil {
		return in, err
	}
	for _, gap := range gaps {
		if probeID == "" || gap.ProbeID == probeID {
			in.Gaps = append(in.Gaps, gap)
		}
	}
	return in, nil
}

// readHistorySeeds returns, per (probe, generation, stream), the highest-seq
// observation before lookback. Observations are never pruned, so ranking every
// older row (the former ROW_NUMBER() query) made each work item cost grow with
// the monitor's whole history (#196). Here each stream costs one index seek to
// find it and the reads of readHistorySeed.
func readHistorySeeds(ctx context.Context, tx bun.Tx, monitorID int64, probeIDs []string, generations []int64, lookback time.Time) ([]probeObservationModel, error) {
	var seeds []probeObservationModel
	for _, probeID := range probeIDs {
		for _, generation := range generations {
			stream := ""
			for {
				var next []string
				if err := tx.NewSelect().Model((*probeObservationModel)(nil)).Column("stream_id").
					Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ? AND stream_id > ?", monitorID, probeID, generation, stream).
					Order("stream_id ASC").Limit(1).Scan(ctx, &next); err != nil {
					return nil, err
				}
				if len(next) == 0 {
					break
				}
				stream = next[0]
				seed, err := readHistorySeed(ctx, tx, monitorID, probeID, generation, stream, lookback)
				if err != nil {
					return nil, err
				}
				seeds = append(seeds, seed...)
				if len(seeds) > 10000 {
					return nil, domain.ErrValidation
				}
			}
		}
	}
	return seeds, nil
}

// readHistorySeed returns the highest-seq observation of one stream before
// lookback, or nothing. A backward seq scan has to fetch every row newer than
// lookback for its time, which took seconds per item once the queue was weeks
// behind. Time order finds the same row with one seek unless the clock stepped
// back. Only then does a later sequence carry a time before lookback: it is
// after that row by sequence, but not among the rows since lookback. An index
// covers either set, so comparing them fetches no observation.
func readHistorySeed(ctx context.Context, tx bun.Tx, monitorID int64, probeID string, generation int64, stream string, lookback time.Time) ([]probeObservationModel, error) {
	inStream := func(q *bun.SelectQuery) *bun.SelectQuery {
		return q.Where("monitor_id = ? AND probe_id = ? AND assignment_generation = ? AND stream_id = ?", monitorID, probeID, generation, stream)
	}
	var seed []probeObservationModel
	if err := inStream(tx.NewSelect().Model(&seed)).Where("observed_at < ?", lookback).
		Order("observed_at DESC", "id DESC").Limit(1).Scan(ctx); err != nil || len(seed) == 0 {
		return nil, err
	}
	// Do not join this result back to the observations: it is nearly always
	// empty, but MariaDB may then scan the whole table to find that out.
	later := inStream(tx.NewSelect().Table("probe_observations").Column("id")).Where("seq > ?", seed[0].Seq)
	recent := inStream(tx.NewSelect().Table("probe_observations").Column("id")).Where("observed_at >= ?", lookback)
	var steppedBack []int64
	if err := tx.NewRaw("? EXCEPT ? LIMIT 1", later, recent).Scan(ctx, &steppedBack); err != nil {
		return nil, err
	}
	if len(steppedBack) == 0 {
		return seed, nil
	}
	seed = nil
	err := inStream(tx.NewSelect().Model(&seed)).Where("observed_at < ?", lookback).
		Order("seq DESC", "id DESC").Limit(1).Scan(ctx)
	return seed, err
}

func readHistoryChildren(ctx context.Context, tx bun.Tx, row probeDirtyBucketModel) ([]domain.RegionalHistoryRollup, error) {
	resolution := ""
	limit := 0
	switch row.Resolution {
	case domain.DirtyResolution1h:
		resolution = domain.DirtyResolution1m
		limit = 60
	case domain.DirtyResolution1d:
		resolution = domain.DirtyResolution1h
		limit = 24
	default:
		return nil, nil
	}
	var children []AggregateModel
	if err := tx.NewSelect().Model(&children).ModelTableExpr("heartbeat_"+resolution+" AS aggregate_model").Where("monitor_id = ? AND probe_id = ? AND bucket >= ? AND bucket < ?", row.MonitorID, row.ProbeID, row.Bucket.UTC(), row.Bucket.UTC().Add(historyBucketWidth(row.Resolution))).Order("bucket ASC", "id ASC").Limit(int64(limit + 1)).Scan(ctx); err != nil {
		return nil, err
	}
	if len(children) > limit {
		return nil, domain.ErrValidation
	}
	out := make([]domain.RegionalHistoryRollup, 0, len(children))
	for _, child := range children {
		out = append(out, domain.RegionalHistoryRollup{MonitorID: child.MonitorID, ProbeID: child.ProbeID, Resolution: resolution, Bucket: child.Bucket.UTC(), UpCount: child.UpCount, DownCount: child.DownCount, PendingCount: child.PendingCount, MaintCount: child.MaintCount, UnknownCount: child.UnknownCount, TotalChecks: child.TotalChecks, PingCount: child.PingCount, AvgPing: child.AvgPing, MinPing: derefInt(child.MinPing), MaxPing: derefInt(child.MaxPing), Durations: child.durations()})
	}
	return out, nil
}

func readHistoryGaps(ctx context.Context, db bun.IDB, monitorID int64, to time.Time) ([]domain.RegionalHistoryGap, error) {
	var rows []replayGapModel
	if err := db.NewSelect().Model(&rows).Where("observed_from < ?", to.UTC()).Where("probe_id IN (SELECT probe_id FROM monitor_probe_assignment_history WHERE monitor_id = ?)", monitorID).Order("observed_from ASC", "probe_id ASC", "stream_id ASC", "from_seq ASC").Limit(10001).Scan(ctx); err != nil {
		return nil, err
	}
	if len(rows) > 10000 {
		return nil, domain.ErrValidation
	}
	out := make([]domain.RegionalHistoryGap, 0, len(rows))
	for _, row := range rows {
		var ids []int64
		if err := json.Unmarshal([]byte(row.AffectedMonitorIDs), &ids); err != nil {
			return nil, err
		}
		if len(ids) > 0 && !slices.Contains(ids, monitorID) {
			continue
		}
		out = append(out, domain.RegionalHistoryGap{ProbeID: row.ProbeID, StreamID: row.StreamID, FromSeq: row.FromSeq, ThroughSeq: row.ThroughSeq, From: row.ObservedFrom.UTC(), Through: row.ObservedThrough.UTC()})
	}
	return out, nil
}

func saveHistoryAggregate(ctx context.Context, tx bun.Tx, bucket probeDirtyBucketModel, a domain.RegionalHistoryRollup) error {
	if a.MonitorID != bucket.MonitorID || a.ProbeID != bucket.ProbeID || a.Resolution != bucket.Resolution || !a.Bucket.Equal(bucket.Bucket) {
		return domain.ErrValidation
	}
	table := "heartbeat_" + bucket.Resolution
	if historyBucketWidth(bucket.Resolution) == 0 || bucket.Resolution == domain.DirtyResolutionOverall {
		return domain.ErrValidation
	}
	m := AggregateModel{MonitorID: a.MonitorID, ProbeID: a.ProbeID, Bucket: a.Bucket.UTC(), UpCount: a.UpCount, DownCount: a.DownCount, PendingCount: a.PendingCount, MaintCount: a.MaintCount, UnknownCount: a.UnknownCount, TotalChecks: a.TotalChecks, PingCount: a.PingCount, AvgPing: a.AvgPing, MinPing: &a.MinPing, MaxPing: &a.MaxPing, HistoryManaged: true, UpUS: a.Durations.Up.Microseconds(), DownUS: a.Durations.Down.Microseconds(), PendingUS: a.Durations.Pending.Microseconds(), UnknownUS: a.Durations.Unknown.Microseconds(), MaintenanceUS: a.Durations.Maintenance.Microseconds(), PausedUS: a.Durations.Paused.Microseconds()}
	q := tx.NewInsert().Model(&m).ModelTableExpr(table)
	if tx.Dialect().Name() == dialect.MySQL {
		q = q.On("DUPLICATE KEY UPDATE")
	} else {
		q = q.On(AggregateConflictTarget)
	}
	for _, column := range []string{"up_count", "down_count", "pending_count", "maint_count", "unknown_count", "total_checks", "ping_count", "avg_ping", "min_ping", "max_ping", "history_managed", "up_us", "down_us", "pending_us", "unknown_us", "maintenance_us", "paused_us"} {
		if tx.Dialect().Name() == dialect.MySQL {
			q = q.Set("? = VALUES(?)", bun.Ident(column), bun.Ident(column))
		} else {
			q = q.Set("? = EXCLUDED.?", bun.Ident(column), bun.Ident(column))
		}
	}
	_, err := q.Exec(ctx)
	return err
}

// replaceHistoryWindowTx replaces a monitor's intervals inside [from, to) and
// keeps the parts of adjacent intervals outside it. Intervals of one monitor
// never overlap, so only the last one that starts by `from` can reach into the
// window. Without that lower bound the query reads and locks the monitor's
// whole history for every replaced minute, because no index covers ended_at.
//
// The bound is a plain read on purpose. The locking read then runs forward from
// it, so after waiting for a concurrent writer it also sees the rows that
// writer put in place of the one it was waiting for.
func replaceHistoryWindowTx(ctx context.Context, tx bun.Tx, monitorID int64, from, to time.Time, intervals []domain.MonitorHealthInterval) error {
	var overlaps []monitorHealthHistoryModel
	query := tx.NewSelect().Model(&overlaps).Where("monitor_id = ? AND started_at < ? AND (ended_at IS NULL OR ended_at > ?)", monitorID, to, from)
	var first time.Time
	err := tx.NewSelect().Model((*monitorHealthHistoryModel)(nil)).Column("started_at").
		Where("monitor_id = ? AND started_at <= ?", monitorID, from).
		Order("started_at DESC", "id DESC").Limit(1).Scan(ctx, &first)
	if err == nil {
		query = query.Where("started_at >= ?", first.UTC())
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if tx.Dialect().Name() == dialect.MySQL {
		query = query.For("UPDATE")
	}
	if err := query.Scan(ctx); err != nil {
		return err
	}
	for _, row := range overlaps {
		if _, err := tx.NewDelete().Model(&row).WherePK().Exec(ctx); err != nil {
			return err
		}
		if row.StartedAt.Before(from) {
			left := row
			left.ID = 0
			left.EndedAt = &from
			if _, err := tx.NewInsert().Model(&left).Exec(ctx); err != nil {
				return err
			}
		}
		if row.EndedAt == nil || row.EndedAt.After(to) {
			right := row
			right.ID = 0
			right.StartedAt = to
			if _, err := tx.NewInsert().Model(&right).Exec(ctx); err != nil {
				return err
			}
		}
	}
	rows := make([]monitorHealthHistoryModel, 0, len(intervals))
	for _, interval := range intervals {
		if interval.From.Before(from) || interval.To.After(to) || !interval.From.Before(interval.To) {
			return domain.ErrValidation
		}
		rows = append(rows, healthHistoryModel(monitorID, 0, interval))
	}
	for chunk := range slices.Chunk(rows, 500) {
		if _, err := tx.NewInsert().Model(&chunk).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (r *RegionalCommitStore) expandHistoryGap(ctx context.Context, now time.Time, projector ports.ProbeHistoryProjector) (bool, error) {
	var candidate replayGapModel
	err := r.db.NewSelect().Model(&candidate).Where("recompute_pending = ? AND recompute_bucket < ?", true, now.Truncate(time.Minute)).Order("observed_from ASC", "probe_id ASC", "stream_id ASC", "from_seq ASC").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	changed := false
	err = r.db.RunInTx(ctx, historyTxOptions(r.db), func(ctx context.Context, tx bun.Tx) error {
		if tx.Dialect().Name() != dialect.MySQL {
			if _, err := tx.ExecContext(ctx, "UPDATE probe_telemetry_gaps SET recompute_pending = recompute_pending WHERE probe_id = ? AND stream_id = ? AND from_seq = ?", candidate.ProbeID, candidate.StreamID, candidate.FromSeq); err != nil {
				return err
			}
		}
		var gap replayGapModel
		q := tx.NewSelect().Model(&gap).Where("probe_id = ? AND stream_id = ? AND from_seq = ?", candidate.ProbeID, candidate.StreamID, candidate.FromSeq)
		if tx.Dialect().Name() == dialect.MySQL {
			q = q.For("UPDATE")
		}
		if err := q.Scan(ctx); err != nil {
			return err
		}
		if !gap.RecomputePending {
			return nil
		}
		var ids []int64
		if err := json.Unmarshal([]byte(gap.AffectedMonitorIDs), &ids); err != nil {
			return err
		}
		var monitor MonitorModel
		mq := tx.NewSelect().Model(&monitor).Where("id >= ?", gap.RecomputeMonitorID).Where("id IN (SELECT monitor_id FROM monitor_probe_assignment_history WHERE probe_id = ?)", gap.ProbeID).Order("id ASC").Limit(1)
		if len(ids) > 0 {
			mq = mq.Where("id IN (?)", bun.List(ids))
		}
		err := mq.Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			gap.RecomputePending = false
		} else if err != nil {
			return err
		} else {
			if gap.RecomputeMonitorID != monitor.ID {
				gap.RecomputeMonitorID = monitor.ID
				gap.RecomputeBucket = gap.ObservedFrom.UTC().Truncate(time.Minute)
			}
			fresh, err := projector.HistoryFreshness(*monitor.ToDomain())
			if err != nil {
				return err
			}
			through := gap.ObservedThrough.UTC().Add(fresh).Truncate(time.Minute)
			if !gap.RecomputeBucket.Before(now.Truncate(time.Minute)) {
				return nil
			}
			if err := markDirtyTx(ctx, tx, domain.DirtyBucketsForObservation(domain.RegionalObservation{MonitorID: monitor.ID, ProbeID: gap.ProbeID, ObservedAt: gap.RecomputeBucket.UTC()})); err != nil {
				return err
			}
			gap.RecomputeBucket = gap.RecomputeBucket.UTC().Add(time.Minute)
			if gap.RecomputeBucket.After(through) {
				gap.RecomputeMonitorID = monitor.ID + 1
				gap.RecomputeBucket = gap.ObservedFrom.UTC().Truncate(time.Minute)
			}
		}
		if _, err := tx.NewUpdate().Model(&gap).Column("recompute_pending", "recompute_monitor_id", "recompute_bucket").WherePK().Exec(ctx); err != nil {
			return fmt.Errorf("advance gap recomputation: %w", err)
		}
		changed = true
		return nil
	})
	return changed, err
}
