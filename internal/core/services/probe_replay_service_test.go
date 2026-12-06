package services_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

type mockReplayRepo struct {
	ingestFn func(ctx context.Context, session domain.ProbeReplaySession, batch domain.ProbeReplayBatch, authorizer ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error)
	cursorFn func(context.Context, domain.ProbeReplaySession) (int64, error)
}

func (m *mockReplayRepo) IngestReplayBatch(ctx context.Context, session domain.ProbeReplaySession, batch domain.ProbeReplayBatch, authorizer ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
	if m.ingestFn != nil {
		return m.ingestFn(ctx, session, batch, authorizer)
	}
	return &domain.ProbeReplayResult{}, nil
}

func (m *mockReplayRepo) ReadSessionCursor(ctx context.Context, session domain.ProbeReplaySession) (int64, error) {
	if m.cursorFn != nil {
		return m.cursorFn(ctx, session)
	}
	return 0, nil
}

func TestProbeReplayServiceRetryRequiresDurableCursor(t *testing.T) {
	session := domain.ProbeReplaySession{HubID: "11111111-1111-4111-8111-111111111111", ProbeID: "22222222-2222-4222-8222-222222222222", StreamID: "33333333-3333-4333-8333-333333333333", OwnerID: "44444444-4444-4444-8444-444444444444", ConnectionGeneration: 1}
	batch := domain.ProbeReplayBatch{ProbeID: session.ProbeID, StreamID: session.StreamID, FirstSeq: 5, LastSeq: 5, Events: []domain.ProbeReplayEvent{{Seq: 5, ObservedAt: time.Now().UTC(), Digest: strings.Repeat("a", 64)}}}
	for _, tc := range []struct {
		name              string
		writeErr, readErr error
		cursor            int64
		retry             bool
	}{
		{name: "rolled back", writeErr: domain.ErrInternal, cursor: 4, retry: true},
		{name: "ambiguous commit", writeErr: domain.ErrInternal, cursor: 5, retry: true},
		{name: "later prefix", writeErr: domain.ErrInternal, cursor: 20, retry: true},
		{name: "storage unavailable", writeErr: domain.ErrInternal, readErr: domain.ErrInternal},
		{name: "restored behind", writeErr: domain.ErrInternal, cursor: 3},
		{name: "stale fence", writeErr: ports.ErrConflict},
		{name: "bad authority", writeErr: domain.ErrProbeKeyMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &mockReplayRepo{ingestFn: func(context.Context, domain.ProbeReplaySession, domain.ProbeReplayBatch, ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
				return nil, tc.writeErr
			}, cursorFn: func(_ context.Context, got domain.ProbeReplaySession) (int64, error) {
				if !errors.Is(tc.writeErr, domain.ErrInternal) {
					t.Fatal("authority error retried")
				}
				if got != session {
					t.Fatal("cursor identity changed")
				}
				return tc.cursor, tc.readErr
			}}
			svc, err := services.NewProbeReplayService(repo, &services.AccessService{})
			if err != nil {
				t.Fatal(err)
			}
			result, err := svc.ProcessBatch(t.Context(), session, batch)
			if errors.Is(err, domain.ErrReplayRetry) != tc.retry {
				t.Fatalf("retry = %v, result %+v", err, result)
			}
			if tc.retry && (result == nil || result.CommittedSeq != min(tc.cursor, batch.LastSeq) || result.AcceptedCount != 0 || result.DuplicateCount != 0 || len(result.Rejected) != 0) {
				t.Fatalf("retry became an ACK: %+v", result)
			}
			if !tc.retry && result != nil {
				t.Fatal("failed cursor supplied progress")
			}
		})
	}
}

func TestProbeReplayWriteTimeout(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cursor      int64
		cancelWrite bool
		cancelRead  bool
		expireRead  bool
		readErr     error
		wantErr     error
	}{
		{name: "rolled back", cursor: 4, wantErr: domain.ErrReplayRetry},
		{name: "ambiguous commit", cursor: 5, wantErr: domain.ErrReplayRetry},
		{name: "replaced during write", readErr: ports.ErrConflict, wantErr: ports.ErrConflict},
		{name: "parent canceled during write", cancelWrite: true, wantErr: context.Canceled},
		{name: "parent canceled during recovery", cancelRead: true, wantErr: context.Canceled},
		{name: "recovery budget expired", expireRead: true, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session := domain.ProbeReplaySession{HubID: "11111111-1111-4111-8111-111111111111", ProbeID: "22222222-2222-4222-8222-222222222222", StreamID: "33333333-3333-4333-8333-333333333333", OwnerID: "44444444-4444-4444-8444-444444444444", ConnectionGeneration: 3}
				batch := domain.ProbeReplayBatch{ProbeID: session.ProbeID, StreamID: session.StreamID, FirstSeq: 5, LastSeq: 5, Events: []domain.ProbeReplayEvent{{Seq: 5, ObservedAt: time.Now().UTC(), Digest: strings.Repeat("a", 64)}}}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				reads := 0
				repo := &mockReplayRepo{
					ingestFn: func(writeCtx context.Context, _ domain.ProbeReplaySession, _ domain.ProbeReplayBatch, _ ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
						if tc.cancelWrite {
							cancel()
						}
						<-writeCtx.Done()
						// A failed write's putative result cannot become an ACK.
						return &domain.ProbeReplayResult{StreamID: batch.StreamID, CommittedSeq: batch.LastSeq, AcceptedCount: 1}, writeCtx.Err()
					},
					cursorFn: func(readCtx context.Context, got domain.ProbeReplaySession) (int64, error) {
						reads++
						deadline, bounded := readCtx.Deadline()
						if readCtx.Err() != nil || got != session || !bounded || time.Until(deadline) != domain.ReplayRecoveryTimeout {
							t.Fatal("recovery lost its fresh, bounded session context")
						}
						if tc.cancelRead {
							cancel()
							<-readCtx.Done()
							return 0, readCtx.Err()
						}
						if tc.expireRead {
							<-readCtx.Done()
						}
						return tc.cursor, tc.readErr
					},
				}
				svc, err := services.NewProbeReplayService(repo, &services.AccessService{})
				if err != nil {
					t.Fatal(err)
				}
				result, err := svc.ProcessBatch(ctx, session, batch)
				if !errors.Is(err, tc.wantErr) || reads > 1 || tc.cancelWrite && reads != 0 {
					t.Fatalf("error %v reads %d result %+v", err, reads, result)
				}
				if tc.wantErr == domain.ErrReplayRetry {
					if result == nil || result.StreamID != session.StreamID || result.CommittedSeq != tc.cursor || result.AcceptedCount != 0 || result.DuplicateCount != 0 || len(result.Rejected) != 0 {
						t.Fatalf("timeout returned an unproven receipt: %+v", result)
					}
				} else if result != nil {
					t.Fatalf("closed session received progress: %+v", result)
				}
			})
		})
	}
}

func TestProbeReplayService_ProcessBatch(t *testing.T) {
	auth := &services.AccessService{}
	repo := &mockReplayRepo{
		ingestFn: func(ctx context.Context, session domain.ProbeReplaySession, batch domain.ProbeReplayBatch, authorizer ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
			return &domain.ProbeReplayResult{
				StreamID:      batch.StreamID,
				CommittedSeq:  batch.LastSeq,
				AcceptedCount: int64(len(batch.Events)),
			}, nil
		},
	}

	svc, err := services.NewProbeReplayService(repo, auth)
	if err != nil {
		t.Fatal(err)
	}

	session := domain.ProbeReplaySession{
		HubID:                "11111111-1111-4111-8111-111111111111",
		ProbeID:              "22222222-2222-4222-8222-222222222222",
		StreamID:             "33333333-3333-4333-8333-333333333333",
		ConnectionGeneration: 1,
		OwnerID:              "44444444-4444-4444-8444-444444444444",
	}

	batch := domain.ProbeReplayBatch{
		ProbeID:  "22222222-2222-4222-8222-222222222222",
		StreamID: "33333333-3333-4333-8333-333333333333",
		FirstSeq: 1,
		LastSeq:  2,
		Events: []domain.ProbeReplayEvent{
			{Seq: 1, Kind: domain.ReplayKindObservation, ObservedAt: time.Now().UTC(), Digest: strings.Repeat("a", 64)},
			{Seq: 2, Kind: domain.ReplayKindObservation, ObservedAt: time.Now().UTC(), Digest: strings.Repeat("a", 64)},
		},
	}

	res, err := svc.ProcessBatch(context.Background(), session, batch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.CommittedSeq != 2 || res.AcceptedCount != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Mismatched probe ID fails with ErrConflict
	badBatch := batch
	badBatch.ProbeID = "probe-other"
	if _, err := svc.ProcessBatch(context.Background(), session, badBatch); err == nil {
		t.Fatal("expected conflict on probe ID mismatch")
	}

	// Non-contiguous sequence bounds fail validation
	badSeqBatch := batch
	badSeqBatch.LastSeq = 5
	if _, err := svc.ProcessBatch(context.Background(), session, badSeqBatch); err == nil {
		t.Fatal("expected validation error on non-contiguous batch")
	}
}

type recordingGroupAlerter struct {
	ids [][]int64
}

func (a *recordingGroupAlerter) OnRegionalEvidence(_ context.Context, monitorIDs []int64) {
	a.ids = append(a.ids, append([]int64(nil), monitorIDs...))
}

func TestProbeReplayServicePagesFolderAfterCommitOnly(t *testing.T) {
	session := domain.ProbeReplaySession{HubID: "11111111-1111-4111-8111-111111111111", ProbeID: "22222222-2222-4222-8222-222222222222", StreamID: "33333333-3333-4333-8333-333333333333", OwnerID: "44444444-4444-4444-8444-444444444444", ConnectionGeneration: 1}
	observation := func(seq, monitorID int64) domain.ProbeReplayEvent {
		return domain.ProbeReplayEvent{Seq: seq, Kind: domain.ReplayKindObservation, ObservedAt: time.Now().UTC(), Digest: strings.Repeat("ab", 32), Observation: &domain.RegionalObservation{MonitorID: monitorID}}
	}
	batch := domain.ProbeReplayBatch{ProbeID: session.ProbeID, StreamID: session.StreamID, FirstSeq: 1, LastSeq: 3, Events: []domain.ProbeReplayEvent{
		observation(1, 7),
		observation(2, 7),
		{Seq: 3, Kind: domain.ReplayKindAlertTransition, ObservedAt: time.Now().UTC(), Digest: strings.Repeat("cd", 32), Incident: &domain.RegionalIncident{MonitorID: 99}},
	}}
	rejected := batch
	rejected.Events = append([]domain.ProbeReplayEvent{}, batch.Events...)
	rejected.Events[0] = observation(1, 8)
	repo := &mockReplayRepo{ingestFn: func(_ context.Context, _ domain.ProbeReplaySession, got domain.ProbeReplayBatch, _ ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
		if got.Events[0].Observation.MonitorID == 8 {
			return &domain.ProbeReplayResult{StreamID: got.StreamID, CommittedSeq: got.LastSeq, AcceptedCount: 2, Rejected: []domain.ProbeReplayRejection{{Seq: 1, Code: "history_cleared"}}}, nil
		}
		return &domain.ProbeReplayResult{StreamID: got.StreamID, CommittedSeq: got.LastSeq, AcceptedCount: 2}, nil
	}}
	svc, err := services.NewProbeReplayService(repo, &services.AccessService{})
	if err != nil {
		t.Fatal(err)
	}
	alerter := &recordingGroupAlerter{}
	svc.SetGroupAlerter(alerter)
	if _, err := svc.ProcessBatch(t.Context(), session, batch); err != nil {
		t.Fatal(err)
	}
	if len(alerter.ids) != 1 || len(alerter.ids[0]) != 1 || alerter.ids[0][0] != 7 {
		t.Fatalf("committed observations did not page their folder once: %+v", alerter.ids)
	}
	if _, err := svc.ProcessBatch(t.Context(), session, rejected); err != nil {
		t.Fatal(err)
	}
	if len(alerter.ids) != 2 || len(alerter.ids[1]) != 1 || alerter.ids[1][0] != 7 {
		t.Fatalf("rejected observation was paged: %+v", alerter.ids)
	}

	repo.ingestFn = func(context.Context, domain.ProbeReplaySession, domain.ProbeReplayBatch, ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
		return nil, ports.ErrConflict
	}
	if _, err := svc.ProcessBatch(t.Context(), session, batch); !errors.Is(err, ports.ErrConflict) {
		t.Fatal(err)
	}
	if len(alerter.ids) != 2 {
		t.Fatal("failed ingest paged a folder")
	}

	repo.ingestFn = func(context.Context, domain.ProbeReplaySession, domain.ProbeReplayBatch, ports.ProbeReplayAuthorizer) (*domain.ProbeReplayResult, error) {
		return nil, domain.ErrInternal
	}
	repo.cursorFn = func(context.Context, domain.ProbeReplaySession) (int64, error) { return 3, nil }
	if _, err := svc.ProcessBatch(t.Context(), session, batch); !errors.Is(err, domain.ErrReplayRetry) {
		t.Fatal(err)
	}
	if len(alerter.ids) != 3 || alerter.ids[2][0] != 7 {
		t.Fatalf("durable ambiguous commit did not page: %+v", alerter.ids)
	}
	repo.cursorFn = func(context.Context, domain.ProbeReplaySession) (int64, error) { return batch.FirstSeq - 1, nil }
	if _, err := svc.ProcessBatch(t.Context(), session, batch); !errors.Is(err, domain.ErrReplayRetry) || len(alerter.ids) != 3 {
		t.Fatal("uncommitted retry paged a folder", err)
	}
}
