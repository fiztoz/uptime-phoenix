package repository

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

type replayReceiptModel struct {
	bun.BaseModel        `bun:"table:probe_telemetry_receipts,alias:rr"`
	ProbeID              string `bun:",pk"`
	StreamID             string `bun:",pk"`
	Seq                  int64  `bun:",pk"`
	Digest               string
	Kind                 string
	RejectionCode        string
	ReceivedAt           time.Time
	SourceAlertID        *string
	TransitionVersion    *int64
	MonitorID            *int64
	AssignmentGeneration *int64
	ConfigRevision       *int64
	Status               *string
	StartedAt            *time.Time
	ResolvedAt           *time.Time
}

// ProbeReplayStore commits mixed remote telemetry under connector authority.
// It only mirrors source results: it has no provider or dispatch dependencies.
type ProbeReplayStore struct {
	db               *bun.DB
	decoder          ports.EdgeConfigDecoder
	protector        ports.ProbeConfigProtector
	commandProtector ports.ProbeCommandProtector
	commandCodec     ports.ProbeAcknowledgementCodec
	configFacts      replayConfigCache
	// perEventReplay forces observation batches through the per-event path
	// mixed batches use. Tests set it to compare both paths; it is not the
	// pre-change baseline (assignment locks and dirty marking stay bulk).
	perEventReplay bool
}

var _ ports.ProbeReplayRepository = (*ProbeReplayStore)(nil)

// NewProbeReplayStore uses the same exact protected snapshots as edge execution.
func NewProbeReplayStore(db *bun.DB, decoder ports.EdgeConfigDecoder, protector ports.ProbeConfigProtector) *ProbeReplayStore {
	return &ProbeReplayStore{db: db, decoder: decoder, protector: protector}
}

// SetCommands enables issued-command correlation before accepting replay.
func (s *ProbeReplayStore) SetCommands(protector ports.ProbeCommandProtector, codec ports.ProbeAcknowledgementCodec) {
	s.commandProtector, s.commandCodec = protector, codec
}

// GetCursor reads registered, nonretired progress without creating a stream.
func (s *ProbeReplayStore) GetCursor(ctx context.Context, probeID, streamID string) (int64, error) {
	return NewProbeConnectorStore(s.db).GetConnectionCursor(ctx, probeID, streamID)
}

// ReadSessionCursor verifies the current replay authority before inviting a
// retry. A replaced owner or retired stream receives no progress information.
func (s *ProbeReplayStore) ReadSessionCursor(ctx context.Context, session domain.ProbeReplaySession) (int64, error) {
	if s == nil || s.db == nil || s.protector == nil || !validCommandSession(session) {
		return 0, domain.ErrValidation
	}
	var cursor int64
	err := runConfigAuthorityTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		authority, err := lockProbeSession(ctx, tx, session, s.protector.KeyHash(session.HubID))
		if err != nil {
			return err
		}
		now, err := replayDatabaseTime(ctx, tx)
		if err != nil {
			return err
		}
		if authority.lease.LeaseUntil <= now.Unix() {
			return ports.ErrConflict
		}
		cursor = authority.stream.CommittedSeq
		return nil
	})
	if err != nil {
		return 0, remoteSyncError(ctx, err)
	}
	return cursor, nil
}

// IngestReplayBatch atomically commits accepted evidence, rejected receipts and
// contiguous progress. Duplicate prefixes read receipts without mutating mirrors.
func (s *ProbeReplayStore) IngestReplayBatch(ctx context.Context, session domain.ProbeReplaySession, batch domain.ProbeReplayBatch, authorizer ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
	if s == nil || s.db == nil || s.decoder == nil || s.protector == nil || authorizer == nil || !domain.ValidProbeReplayBatch(session, batch) {
		return nil, domain.ErrValidation
	}
	var result *domain.ProbeReplayResult
	unreconciledCursor := int64(-1)
	options := configAuthorityTxOptions(s.db)
	observationSnapshot := s.db.Dialect().Name() == dialect.MySQL && batch.Gap == nil && !slices.ContainsFunc(batch.Events, needsReplayDependencies)
	if observationSnapshot {
		options = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	}
	err := runAuthorityTx(ctx, s.db, options, func(ctx context.Context, tx bun.Tx) error {
		unreconciledCursor = -1
		result = &domain.ProbeReplayResult{StreamID: batch.StreamID, Rejected: []domain.ProbeReplayRejection{}}
		if err := lockReplayRegistrations(ctx, tx, session.ProbeID); err != nil {
			return err
		}
		var monitors map[int64]bool
		var err error
		if observationSnapshot {
			// Lock the registration and assignments before the first ordinary
			// read establishes the snapshot. Independent probes can then read their own observation
			// history and missing state without locking each other's insertion gaps.
			// A duplicate prefix needs only its receipts. A current read of the
			// stream, already protected by the probe registration, keeps those
			// old monitor IDs out of the assignment lock set.
			var committed int64
			err = tx.NewRaw("SELECT committed_seq FROM probe_streams WHERE probe_id = ? AND stream_id = ? LOCK IN SHARE MODE", session.ProbeID, session.StreamID).Scan(ctx, &committed)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			monitors, err = lockObservationBatchAssignments(ctx, tx, batch.Events, committed)
			if err != nil {
				return err
			}
		}
		authority, err := lockProbeSession(ctx, tx, session, s.protector.KeyHash(session.HubID))
		if err != nil {
			return err
		}
		stream, lease, now := authority.stream, authority.lease, authority.now
		if stream.RetiredAt != nil {
			return ports.ErrConflict
		}
		if batch.FirstSeq > stream.CommittedSeq && batch.FirstSeq-stream.CommittedSeq != 1 {
			unreconciledCursor = stream.CommittedSeq
			return ports.ErrConflict
		}
		if batch.Gap != nil {
			if err := recordReplayGap(ctx, tx, session, batch.Gap, stream.CommittedSeq, now); err != nil {
				return err
			}
		}
		if !observationSnapshot {
			monitors, err = lockObservationBatchAssignments(ctx, tx, batch.Events, stream.CommittedSeq)
			if err != nil {
				return err
			}
		}
		// Observation-only batches defer current-state and dirty-bucket writes
		// to one flush; mixed batches keep per-event writes, since a later
		// event's authority can read what an earlier one wrote.
		var writes *observationBatchWrites
		if monitors != nil && !s.perEventReplay {
			if writes, err = loadObservationBatchWrites(ctx, tx, batch.Events, stream.CommittedSeq, monitors); err != nil {
				return err
			}
		}
		// Resolve each retained revision at most once in this bounded transaction.
		configs := make(map[int64]*replayConfigFacts)
		for _, event := range batch.Events {
			if event.Seq <= stream.CommittedSeq {
				var receipt replayReceiptModel
				if err := tx.NewSelect().Model(&receipt).Where("probe_id = ? AND stream_id = ? AND seq = ?", session.ProbeID, session.StreamID, event.Seq).Scan(ctx); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						lost, gapErr := sequenceHasGap(ctx, tx, session.ProbeID, session.StreamID, event.Seq)
						if gapErr != nil {
							return gapErr
						}
						if lost {
							result.Rejected = append(result.Rejected, domain.ProbeReplayRejection{Seq: event.Seq, Code: "history_gap"})
							continue
						}
					}
					return err
				}
				if receipt.Digest != event.Digest || receipt.Kind != event.Kind {
					// The source reused a committed sequence for a different
					// event (#192: data directory restored behind the hub
					// cursor). The committed receipt and its evidence are never
					// replaced. Failing the whole batch would wedge the stream
					// forever, so the reused event is permanently rejected and
					// the contiguous suffix past the cursor still commits.
					result.Rejected = append(result.Rejected, domain.ProbeReplayRejection{Seq: event.Seq, Code: domain.ProbeReplaySequenceReused})
					continue
				}
				if receipt.RejectionCode != "" {
					result.Rejected = append(result.Rejected, domain.ProbeReplayRejection{Seq: event.Seq, Code: receipt.RejectionCode})
				} else {
					result.DuplicateCount++
				}
				continue
			}
			// Both hub engines and the edge incident store persist microseconds.
			// Preserve wire digest identity, compare lifecycle identity at that
			// storage precision without mutating the caller's source event.
			if event.Incident != nil {
				incident := *event.Incident
				incident.StartedAt = incident.StartedAt.UTC().Truncate(time.Microsecond)
				if incident.ResolvedAt != nil {
					at := incident.ResolvedAt.UTC().Truncate(time.Microsecond)
					incident.ResolvedAt = &at
				}
				if incident.AckedAt != nil {
					at := incident.AckedAt.UTC().Truncate(time.Microsecond)
					incident.AckedAt = &at
				}
				if incident.CertificateNotAfter != nil {
					// The certificate subject is compared against stored rows, so it is
					// normalised to the same precision both hub engines persist it at.
					at := incident.CertificateNotAfter.UTC().Truncate(time.Microsecond)
					incident.CertificateNotAfter = &at
				}
				event.Incident = &incident
			}
			facts, err := s.replayFacts(ctx, tx, session, event, configs, monitors)
			if err != nil {
				return err
			}
			code, accepted := authorizer.AuthorizeEvent(ctx, facts, event, now)
			if accepted && event.Kind == domain.ReplayKindObservation {
				// History clearing fences replay: evidence under a clear watermark
				// is an acknowledged intentional drop, never a resurrection. The
				// receipt below records it so later replay of the same prefix is
				// discarded idempotently.
				observed := *event.Observation
				observed.ReceivedAt = now
				cleared, err := historyClearCovering(ctx, tx, observed)
				if err != nil {
					return err
				}
				if cleared != nil {
					code, accepted = "history_cleared", false
					if err := countHistoryClearDrop(ctx, tx, *cleared); err != nil {
						return err
					}
				}
			}
			receipt := replayReceiptModel{ProbeID: session.ProbeID, StreamID: session.StreamID, Seq: event.Seq, Digest: event.Digest, Kind: event.Kind, RejectionCode: code, ReceivedAt: now}
			if accepted {
				switch event.Kind {
				case domain.ReplayKindObservation:
					obs := *event.Observation
					obs.ReceivedAt = now
					row := observationModel(obs)
					if _, err := tx.NewInsert().Model(&row).Exec(ctx); err != nil {
						return err
					}
					if writes != nil {
						if err := writes.observe(ctx, tx, obs, now); err != nil {
							return err
						}
					} else {
						if err := markObservationHistoryTx(ctx, tx, obs); err != nil {
							return err
						}
						if err := updateReplayState(ctx, tx, obs, now); err != nil {
							return err
						}
					}
				case domain.ReplayKindAlertTransition, domain.ReplayKindWatchdogTransition:
					incident := *event.Incident
					if err := putIncidentTx(ctx, tx, &incident); err != nil {
						return err
					}
					receipt.SourceAlertID = &incident.SourceAlertID
					receipt.TransitionVersion = &incident.TransitionVersion
					if incident.Scope == domain.IncidentScopeRegional {
						receipt.MonitorID = &incident.MonitorID
						receipt.AssignmentGeneration = &incident.AssignmentGeneration
					}
					receipt.ConfigRevision = &incident.ConfigRevision
					receipt.Status = &incident.Status
					receipt.StartedAt = &incident.StartedAt
					receipt.ResolvedAt = incident.ResolvedAt
				case domain.ReplayKindDeliveryResult:
					delivery := *event.Delivery
					if err := putDeliveryTx(ctx, tx, &delivery, false); err != nil {
						return err
					}
				case domain.ReplayKindConditionTransition:
					// Promoted auxiliary state is mirrored exactly as the source
					// evaluated it; nothing here recomputes promotion.
					transition := *event.Condition
					if err := mirrorRemoteConditionTransition(ctx, tx, session.ProbeID, transition.AssignmentGeneration, transition.MonitorID, event.Seq, transition); err != nil {
						return err
					}
				default:
					return domain.ErrValidation
				}
				result.AcceptedCount++
			} else {
				if code == "" || len(code) > 128 {
					return domain.ErrValidation
				}
				result.Rejected = append(result.Rejected, domain.ProbeReplayRejection{Seq: event.Seq, Code: code})
			}
			if _, err := tx.NewInsert().Model(&receipt).Exec(ctx); err != nil {
				return err
			}
		}
		if writes != nil {
			if err := writes.flush(ctx, tx); err != nil {
				return err
			}
		}
		if batch.LastSeq > stream.CommittedSeq {
			if _, err := tx.NewUpdate().Table("probe_streams").Set("committed_seq = ?", batch.LastSeq).Set("updated_at = ?", now).Where("probe_id = ? AND stream_id = ?", session.ProbeID, session.StreamID).Exec(ctx); err != nil {
				return err
			}
		}
		committedAt, err := replayDatabaseTime(ctx, tx)
		if err != nil {
			return err
		}
		if lease.LeaseUntil <= committedAt.Unix() {
			return ports.ErrConflict
		}
		// A bounded ACK proves this request's entire prefix, even if the stream
		// already holds more. Never ask an edge to prune beyond the batch sent.
		result.CommittedSeq = batch.LastSeq
		return nil
	})
	if err != nil {
		if unreconciledCursor >= 0 && errors.Is(err, ports.ErrConflict) {
			// Retrying cannot help: the session closes and the source reconnects
			// into the same refusal until an operator reconciles the stream.
			slog.Error("probe telemetry stream cannot be reconciled: the batch skips past the hub cursor, ingest refused",
				"probe_id", session.ProbeID, "stream_id", session.StreamID,
				"first_seq", batch.FirstSeq, "last_seq", batch.LastSeq, "hub_committed_seq", unreconciledCursor,
				"hint", "the hub was likely restored behind the probe's acknowledged history; see the restored-hub recovery procedure")
		}
		return nil, remoteSyncError(ctx, err)
	}
	return result, nil
}

func needsReplayDependencies(event domain.ProbeReplayEvent) bool {
	return event.Kind != domain.ReplayKindObservation || event.Observation == nil || event.Incident != nil || event.Condition != nil || event.Delivery != nil
}

// Observation-only batches have no parent dependencies. Acquire their monitor
// authority in ID order before processing events in source sequence order. This
// avoids a cycle with the local source reader's assignment scan when source
// sequences revisit an earlier monitor. Mixed batches retain per-event fencing:
// delivery authority can depend on a transition accepted earlier in the batch.
func lockObservationBatchAssignments(ctx context.Context, tx bun.Tx, events []domain.ProbeReplayEvent, committed int64) (map[int64]bool, error) {
	monitors := make(map[int64]bool)
	for _, event := range events {
		if event.Seq <= committed {
			continue
		}
		if needsReplayDependencies(event) {
			return nil, nil
		}
		if o := event.Observation; o.MonitorID > 0 && o.ConfigRevision > 0 {
			monitors[o.MonitorID] = false
		}
	}
	ids := make([]int64, 0, len(monitors))
	for id := range monitors {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return monitors, nil
	}
	// Assignment revisions fence evidence through commit. Concurrent probes can
	// read the same revisions while replacement and deletion wait for them.
	slices.Sort(ids)
	var found []int64
	if tx.Dialect().Name() == dialect.MySQL {
		var err error
		found, err = lockMariaDBObservationMonitors(ctx, tx, ids)
		if err != nil {
			return nil, err
		}
	} else {
		if err := tx.NewSelect().Table("monitors").Column("id").Where("id IN (?)", bun.List(ids)).Order("id ASC").Scan(ctx, &found); err != nil {
			return nil, err
		}
		if len(found) > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE monitor_probe_assignment_sets SET revision = revision WHERE monitor_id IN (?)", bun.List(found)); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range found {
		monitors[id] = true
	}
	return monitors, nil
}

func lockReplayAssignment(ctx context.Context, tx bun.Tx, monitorID int64) (bool, error) {
	exists, err := tx.NewSelect().Table("monitors").Where("id = ?", monitorID).Exists(ctx)
	if err != nil {
		return false, err
	}
	// Retain the same authority lock and SERIALIZABLE absent/deletion predicates.
	if exists {
		if _, err := tx.ExecContext(ctx, "UPDATE monitor_probe_assignment_sets SET revision = revision WHERE monitor_id = ?", monitorID); err != nil {
			return false, err
		}
	}
	return exists, nil
}

func replayDatabaseTime(ctx context.Context, tx bun.IDB) (time.Time, error) {
	query := "SELECT strftime('%Y-%m-%d %H:%M:%f', 'now')"
	if tx.Dialect().Name() == dialect.MySQL {
		query = "SELECT DATE_FORMAT(UTC_TIMESTAMP(6), '%Y-%m-%d %H:%i:%s.%f')"
	}
	var value string
	if err := tx.NewRaw(query).Scan(ctx, &value); err != nil {
		return time.Time{}, err
	}
	return time.ParseInLocation("2006-01-02 15:04:05.999999", value, time.UTC)
}

// replayClockPrecision is the resolution of replayDatabaseTime: SQLite's %f is
// milliseconds, MariaDB's UTC_TIMESTAMP(6) microseconds.
func replayClockPrecision(name dialect.Name) time.Duration {
	if name == dialect.MySQL {
		return time.Microsecond
	}
	return time.Millisecond
}

// observedInReplayFuture reports whether evidence is genuinely ahead of the
// database clock. Both sides are compared at the clock's own precision, so a
// sample taken in the same clock tick as ingest is not mistaken for the future.
func observedInReplayFuture(name dialect.Name, observed, now time.Time) bool {
	return observed.Truncate(replayClockPrecision(name)).After(now)
}

func (s *ProbeReplayStore) replayFacts(ctx context.Context, tx bun.Tx, session domain.ProbeReplaySession, event domain.ProbeReplayEvent, configs map[int64]*replayConfigFacts, monitors map[int64]bool) (domain.ProbeReplayAuthorityFacts, error) {
	f := domain.ProbeReplayAuthorityFacts{ProbeID: session.ProbeID, StreamID: session.StreamID, Channels: map[int64]int64{}}
	switch {
	case event.Observation != nil:
		f.MonitorID = event.Observation.MonitorID
		f.ConfigRevision = event.Observation.ConfigRevision
	case event.Condition != nil:
		c := event.Condition
		f.MonitorID = c.MonitorID
		f.ConfigRevision = c.ConfigRevision
		found, err := remoteConditionEvidenceFound(ctx, tx, c.MonitorID, session.ProbeID, c.AssignmentGeneration, c.Kind)
		if err != nil {
			return f, err
		}
		f.ConditionEvidenceFound = found
		if c.SourceAlertID != nil {
			var referenced probeIncidentModel
			err := tx.NewSelect().Model(&referenced).Where("source_alert_id = ?", *c.SourceAlertID).Scan(ctx)
			if err == nil {
				v := incidentFromModel(&referenced)
				f.ReferencedIncident = &v
			} else if !errors.Is(err, sql.ErrNoRows) {
				return f, err
			}
		}
	case event.Incident != nil:
		i := event.Incident
		f.MonitorID = i.MonitorID
		f.ConfigRevision = i.ConfigRevision
		var prior probeIncidentModel
		err := tx.NewSelect().Model(&prior).Where("source_alert_id = ?", i.SourceAlertID).Scan(ctx)
		if err == nil {
			v := incidentFromModel(&prior)
			f.PriorIncident = &v
		} else if !errors.Is(err, sql.ErrNoRows) {
			return f, err
		}
		if i.Status == domain.AlertStatusAcked && i.AckCommandID != "" {
			f.IssuedAcknowledgement, err = s.issuedAcknowledgement(ctx, tx, session, i.AckCommandID)
			if err != nil {
				return f, err
			}
		}
	case event.Delivery != nil:
		d := event.Delivery
		var parent replayReceiptModel
		err := tx.NewSelect().Model(&parent).Where("source_alert_id = ? AND transition_version = ? AND probe_id = ? AND rejection_code = ''", d.SourceAlertID, d.SourceTransitionVersion, session.ProbeID).Scan(ctx)
		if err == nil {
			if parent.ConfigRevision == nil || parent.Status == nil || parent.StartedAt == nil {
				return f, domain.ErrInternal
			}
			f.ParentTransition = &domain.RegionalIncident{SourceAlertID: d.SourceAlertID, TransitionVersion: d.SourceTransitionVersion, ProbeID: session.ProbeID, ConfigRevision: *parent.ConfigRevision, Status: *parent.Status, StartedAt: parent.StartedAt.UTC(), ResolvedAt: utcTimePtr(parent.ResolvedAt)}
			switch parent.Kind {
			case domain.ReplayKindWatchdogTransition:
				if parent.MonitorID != nil || parent.AssignmentGeneration != nil {
					return f, domain.ErrInternal
				}
				f.ParentTransition.Scope, f.ParentTransition.SubjectKind = domain.IncidentScopeProbeConnection, domain.IncidentSubjectWatchdog
			case domain.ReplayKindAlertTransition:
				if parent.MonitorID == nil || parent.AssignmentGeneration == nil {
					return f, domain.ErrInternal
				}
				f.MonitorID = *parent.MonitorID
				f.ParentTransition.MonitorID, f.ParentTransition.AssignmentGeneration = *parent.MonitorID, *parent.AssignmentGeneration
				f.ParentTransition.Scope = domain.IncidentScopeRegional
				// The subject decides which delivery kinds may follow, so it is read back
				// from the accepted mirror instead of being assumed. Subject kind is
				// immutable for an incident ID, so the stored row is authoritative.
				// Deleting a monitor deletes that row: then only this event is refused.
				var subjectKind string
				if err := tx.NewRaw("SELECT subject_kind FROM probe_incidents WHERE source_alert_id = ?", d.SourceAlertID).Scan(ctx, &subjectKind); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return f, err
				}
				f.ParentTransition.SubjectKind = subjectKind
			default:
				return f, domain.ErrInternal
			}
			f.ConfigRevision = *parent.ConfigRevision
			if d.EventKind == domain.DeliveryEventProbeConnection || d.NotificationVersion > f.ConfigRevision {
				// V1 dependency versions equal their enclosing snapshot revision.
				// A resend can use a newer graph without another outage transition.
				f.ConfigRevision = d.NotificationVersion
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return f, err
		}
		var prior probeDeliveryModel
		err = tx.NewSelect().Model(&prior).Where("delivery_id = ?", d.DeliveryID).Scan(ctx)
		if err == nil {
			v := deliveryFromModel(&prior)
			f.PriorDelivery = &v
		} else if !errors.Is(err, sql.ErrNoRows) {
			return f, err
		}
		f.DeliveryIntentExists, err = deliveryIDExistsTx(ctx, tx, "probe_delivery_intents", d.DeliveryID)
		if err != nil {
			return f, err
		}
	}
	var sourceID string
	if event.Incident != nil {
		sourceID = event.Incident.SourceAlertID
	} else if event.Delivery != nil {
		sourceID = event.Delivery.SourceAlertID
	}
	if sourceID != "" {
		owned, err := hubOwnsWatchdogIncident(ctx, tx, sourceID)
		if err != nil {
			return f, err
		}
		f.HubOwnedIncident = owned
		if owned {
			return f, nil
		}
	}
	if f.ConfigRevision <= 0 {
		return f, nil
	}
	if f.MonitorID > 0 {
		var err error
		if monitors != nil {
			f.MonitorExists = monitors[f.MonitorID]
		} else {
			f.MonitorExists, err = lockReplayAssignment(ctx, tx, f.MonitorID)
			if err != nil {
				return f, err
			}
		}
		var history []probeAssignmentHistoryModel
		if err := tx.NewSelect().Model(&history).Where("monitor_id = ? AND probe_id = ? AND started_at <= ?", f.MonitorID, session.ProbeID, event.ObservedAt.UTC()).Where("ended_at IS NULL OR ended_at > ?", event.ObservedAt.UTC()).Scan(ctx); err != nil {
			return f, err
		}
		for _, row := range history {
			interval := domain.AssignmentInterval{ProbeID: row.ProbeID, Generation: row.Generation, Revision: row.Revision, Policy: row.HealthPolicy, From: row.StartedAt.UTC()}
			if row.EndedAt != nil {
				interval.To = row.EndedAt.UTC()
			}
			f.AssignmentHistory = append(f.AssignmentHistory, interval)
		}
	}
	resolved, found := configs[f.ConfigRevision]
	if !found {
		var snapshot probeConfigModel
		err := tx.NewSelect().Model(&snapshot).Where("probe_id = ? AND revision = ?", session.ProbeID, f.ConfigRevision).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			configs[f.ConfigRevision] = nil
			return f, nil
		}
		if err != nil {
			return f, err
		}
		if snapshot.HubID != session.HubID {
			return f, ports.ErrConflict
		}
		value, err := s.configFactsFor(ctx, &snapshot, session)
		if err != nil {
			return f, err
		}
		resolved = value
		configs[f.ConfigRevision] = resolved
	}
	if resolved == nil {
		return f, nil
	}
	f.ConfigFound = true
	f.ConfigEffectiveAt = resolved.effectiveAt
	if f.MonitorID == 0 {
		f.WatchdogEnabled = resolved.watchdogEnabled
		for id, version := range resolved.watchdogChannels {
			f.Channels[id] = version
		}
		return f, nil
	}
	if i, ok := resolved.byMonitor[f.MonitorID]; ok {
		a := resolved.assignments[i]
		f.ConfigAssignment = &domain.EdgeAssignmentIdentity{MonitorID: a.monitorID, Generation: a.generation, Active: a.active}
		for id, version := range a.channels {
			f.Channels[id] = version
		}
	}
	return f, nil
}

// configFactsFor returns the authorization facts of one stored snapshot,
// decrypting and decoding it only the first time this exact ciphertext is seen.
func (s *ProbeReplayStore) configFactsFor(ctx context.Context, snapshot *probeConfigModel, session domain.ProbeReplaySession) (*replayConfigFacts, error) {
	key := newReplayConfigKey(snapshot)
	if facts, ok := s.configFacts.get(key); ok {
		return facts, nil
	}
	plain, err := s.protector.Open(ctx, snapshot.domain().ProbeConfigMetadata, snapshot.ProtectedPayload)
	if err != nil {
		return nil, err
	}
	resolved, err := s.decoder.DecodeEdge(ctx, plain, domain.ProbeConfigTarget{HubID: session.HubID, ProbeID: session.ProbeID})
	clear(plain)
	if err != nil {
		return nil, err
	}
	facts := deriveReplayConfigFacts(resolved)
	s.configFacts.put(key, facts)
	return facts, nil
}

func updateReplayState(ctx context.Context, tx bun.Tx, obs domain.RegionalObservation, now time.Time) error {
	if err := syncRemoteConditionMeasurements(ctx, tx, obs); err != nil {
		return err
	}
	_, err := updateCurrentProbeState(ctx, tx, replayObservationState(obs, now), now, false)
	return err
}

func replayObservationState(obs domain.RegionalObservation, now time.Time) domain.RegionalState {
	return domain.RegionalState{TLS: obs.TLS, MonitorID: obs.MonitorID, ProbeID: obs.ProbeID, AssignmentGeneration: obs.AssignmentGeneration, StreamID: obs.StreamID, Seq: obs.Seq, ConfigRevision: obs.ConfigRevision, Status: obs.Status, DownCount: obs.DownCount, Ping: obs.Ping, Message: obs.Message, ObservedAt: obs.ObservedAt.UTC(), ReceivedAt: now}
}

func updateCurrentProbeState(ctx context.Context, tx bun.Tx, state domain.RegionalState, now time.Time, snapshot bool) (bool, error) {
	if observedInReplayFuture(tx.Dialect().Name(), state.ObservedAt, now) {
		return false, nil
	}
	var assignment probeAssignmentModel
	err := tx.NewSelect().Model(&assignment).Where("monitor_id = ? AND probe_id = ? AND active = ?", state.MonitorID, state.ProbeID, true).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if assignment.Generation != state.AssignmentGeneration {
		return false, nil
	}
	var missing probeMissingStateModel
	err = tx.NewSelect().Model(&missing).Where("monitor_id = ? AND probe_id = ?", state.MonitorID, state.ProbeID).Scan(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	missingRow := &missing
	if err != nil {
		missingRow = nil
	}
	if missingSuppresses(missingRow, state) {
		return false, nil
	}
	var existing monitorProbeStateModel
	err = tx.NewSelect().Model(&existing).Where("monitor_id = ? AND probe_id = ?", state.MonitorID, state.ProbeID).Scan(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	existingRow := &existing
	if err != nil {
		existingRow = nil
	}
	next, apply, moved, err := nextCurrentProbeState(missingRow, existingRow, state, snapshot)
	if err != nil || !apply {
		return false, err
	}
	if _, err := tx.NewDelete().Model((*probeMissingStateModel)(nil)).Where("monitor_id = ? AND probe_id = ?", next.MonitorID, next.ProbeID).Exec(ctx); err != nil {
		return false, err
	}
	if err := upsertRegionalState(ctx, tx, next); err != nil {
		return false, err
	}
	if snapshot {
		// A complete snapshot replaces the evaluated condition projection and
		// clears omitted kinds while retaining their historical samples.
		if err := replaceRemoteConditions(ctx, tx, next); err != nil {
			return false, err
		}
	}
	return moved, replaceRemoteTLSInfo(ctx, tx, next)
}

// missingSuppresses reports whether a stream-reset or missing-snapshot fence
// already covers this sequence of the same assignment and stream.
func missingSuppresses(missing *probeMissingStateModel, state domain.RegionalState) bool {
	return missing != nil && missing.AssignmentGeneration == state.AssignmentGeneration && missing.StreamID == state.StreamID && missing.SnapshotSeq >= state.Seq
}

// nextCurrentProbeState decides, without I/O, what one state that passed the
// assignment and missing-state checks does to the stored current state:
// whether it applies, the row it writes, and whether health inputs moved.
func nextCurrentProbeState(missing *probeMissingStateModel, existing *monitorProbeStateModel, state domain.RegionalState, snapshot bool) (domain.RegionalState, bool, bool, error) {
	if existing != nil {
		// The source sequence is the ordering clock, including after an NTP step.
		if existing.AssignmentGeneration > state.AssignmentGeneration || existing.StreamID == state.StreamID && (existing.Seq > state.Seq || existing.Seq == state.Seq && !snapshot) {
			return state, false, false, nil
		}
		if existing.StreamID == state.StreamID && existing.Seq == state.Seq {
			// Snapshot-only incident references may advance without a new check,
			// but the immutable availability observation cannot change identity.
			if !domain.SameTLSObservation(existing.TLSJSON.evidence(), state.TLS) || snapshot && contradictsConditionEvidence(existing.ConditionsJSON, state.Conditions) || existing.Status != int(state.Status) || existing.DownCount != state.DownCount || existing.Ping != state.Ping || existing.Message != state.Message || !existing.ObservedAt.UTC().Truncate(time.Microsecond).Equal(state.ObservedAt.UTC().Truncate(time.Microsecond)) {
				return state, false, false, ports.ErrConflict
			}
		}
	}
	// A snapshot that repeats the committed observation, with the same
	// evaluated conditions and incident reference and no omission marker to
	// clear, rewrites the row but leaves everything health is derived from as
	// it was. Freshness follows observed_at, not received_at.
	moved := !(existing != nil && missing == nil && existing.AssignmentGeneration == state.AssignmentGeneration && existing.StreamID == state.StreamID && existing.Seq == state.Seq &&
		sameConditionEvidence(existing.ConditionsJSON, state.Conditions) && sameSourceAlert(existing.ActiveSourceAlertID, state.ActiveSourceAlertID))
	if existing != nil && existing.AssignmentGeneration == state.AssignmentGeneration {
		state.LastSuccessAt = utcTimePtr(existing.LastSuccessAt)
		if !snapshot {
			state.ActiveSourceAlertID = existing.ActiveSourceAlertID
			// Raw replay carries no evaluated condition state; the last accepted
			// evaluation (snapshot or transition mirror) stays authoritative.
			state.Conditions = conditionEvidenceListDomain(existing.ConditionsJSON)
		}
	}
	if state.Status == domain.StatusUp {
		at := state.ObservedAt.UTC()
		state.LastSuccessAt = &at
	}
	return state, true, moved, nil
}
