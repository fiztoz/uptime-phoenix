package services

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// A healthy peer sends a frame every 15 seconds and is evaluated every 5 seconds.
func TestProbeWatchdog_ShortLossInterval(t *testing.T) {
	for _, lost := range []int32{1, 10, 15, 20, 30, 31, 45, 90} {
		settings := domain.DefaultProbeWatchdogSettings()
		settings.LostAfterSeconds = lost
		w, err := NewProbeWatchdogTimer(settings.Timing(), 0, true)
		if err != nil {
			t.Fatal(err)
		}
		open, opened, resolved := false, 0, 0
		// The peer is healthy, then away between the minutes 5 and 10, then healthy again.
		for at := time.Second; at < 15*time.Minute; at += time.Second {
			away := at >= 5*time.Minute && at < 10*time.Minute
			if !away && at%(15*time.Second) == 0 {
				if err := w.Health(at, true); err != nil {
					t.Fatal(err)
				}
			}
			if at%(5*time.Second) != 0 {
				continue
			}
			got, err := w.Evaluate(at, open)
			if err != nil {
				t.Fatal(err)
			}
			switch got.Action {
			case domain.ProbeWatchdogOpen:
				if at < 5*time.Minute {
					t.Fatalf("lost_after_seconds %d: alert at %s about a healthy peer", lost, at)
				}
				open, opened = true, opened+1
			case domain.ProbeWatchdogResolve:
				open, resolved = false, resolved+1
			}
		}
		if opened != 1 || resolved != 1 {
			t.Errorf("lost_after_seconds %d: %d alerts and %d recoveries, want one each", lost, opened, resolved)
		}
	}
}

// racingTLSRepo runs a function between the read and the write of a check.
type racingTLSRepo struct {
	*certFakeTLSRepo
	afterRead func()
	readErr   error
	writeErr  error
	writes    int
}

func (r *racingTLSRepo) GetByMonitorID(ctx context.Context, id int64) (*ports.TLSInfo, error) {
	if r.readErr != nil {
		return nil, r.readErr
	}
	info, err := r.certFakeTLSRepo.GetByMonitorID(ctx, id)
	if run := r.afterRead; run != nil {
		r.afterRead = nil
		run()
	}
	return info, err
}

func (r *racingTLSRepo) Upsert(ctx context.Context, info *ports.TLSInfo) error {
	if r.writeErr != nil {
		return r.writeErr
	}
	r.writes++
	return r.certFakeTLSRepo.Upsert(ctx, info)
}

func TestCertificateAlert_StoredThresholdIsLost(t *testing.T) {
	expiry := time.Now().UTC().AddDate(0, 0, 20)
	metadata := certMeta(20, expiry, "CN=Test")
	result := ports.CheckResult{Status: domain.StatusUp, Metadata: metadata}
	setup := func() (*racingTLSRepo, *certFakeNotifier, *CertificateAlertService, *HeartbeatService) {
		repo, notifier := &racingTLSRepo{certFakeTLSRepo: newCertFakeTLSRepo()}, &certFakeNotifier{}
		alerts := NewCertificateAlertService(repo, notifier, &certFakeMaint{})
		checks := NewHeartbeatService(newFakeHeartbeatRepo(), newFakeBus())
		checks.SetTLSInfoRepo(repo)
		checks.SetCertAlert(alerts)
		return repo, notifier, alerts, checks
	}
	want := func(t *testing.T, repo *racingTLSRepo, notifier *certFakeNotifier) {
		t.Helper()
		if notifier.count() != 1 {
			t.Errorf("the alert was sent %d times, want once", notifier.count())
		}
		if stored := repo.info[1]; stored == nil || stored.LastCertAlertThreshold != 30 || !stored.LastCertAlertNotAfter.Equal(expiry.Truncate(time.Second)) {
			t.Errorf("stored state: %+v", stored)
		}
	}
	record := func(t *testing.T, checks *HeartbeatService) {
		t.Helper()
		if err := checks.Record(t.Context(), testMonitor(true), result); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a check overwrites it", func(t *testing.T) {
		repo, notifier, alerts, checks := setup()
		// A retry outside of the check sends the alert while the check stores the certificate.
		repo.afterRead = func() { alerts.OnCheck(t.Context(), testMonitor(true), metadata) }
		record(t, checks)
		record(t, checks)
		want(t, repo, notifier)
	})
	t.Run("it can't be written", func(t *testing.T) {
		repo, notifier, _, checks := setup()
		repo.writeErr = errors.New("database is away")
		record(t, checks)
		record(t, checks)
		repo.writeErr = nil
		record(t, checks)
		want(t, repo, notifier)
	})
	t.Run("it can't be read", func(t *testing.T) {
		repo, notifier, alerts, checks := setup()
		record(t, checks)
		repo.readErr = errors.New("database is away")
		checks.SetCertAlert(nil) // It would store the threshold again.
		record(t, checks)
		checks.SetCertAlert(alerts)
		repo.readErr = nil
		// Even a new process still finds it.
		alerts.sent = map[certObserver]sentCertAlert{}
		record(t, checks)
		want(t, repo, notifier)
	})
	t.Run("another probe, assignment or certificate is alerted again", func(t *testing.T) {
		_, notifier, alerts, _ := setup()
		alerts.OnCheck(t.Context(), testMonitor(true), metadata)
		local, sent := certObserver{monitorID: 1, probeID: domain.LocalProbeID}, expiry.Truncate(time.Second)
		if alerts.sentThreshold(local, 0, sent) != 30 {
			t.Error("the alert was not remembered")
		}
		if alerts.sentThreshold(local, 2, sent) != 0 {
			t.Error("the alert of an earlier assignment counts for the new one")
		}
		if alerts.sentThreshold(certObserver{monitorID: 1, probeID: "another"}, 0, sent) != 0 {
			t.Error("the alert of one probe counts for another one")
		}
		alerts.OnCheck(t.Context(), testMonitor(true), certMeta(20, expiry.Add(time.Hour), "CN=Test"))
		if notifier.count() != 2 {
			t.Errorf("sent %d alerts, want one per certificate", notifier.count())
		}
	})
}

func TestDeliveryConsumer_AckLinkOfALongOutage(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const day = domain.AlertAckTokenLifetime
	for name, tc := range map[string]struct {
		age      time.Duration
		status   string
		check    domain.Status
		channels int
		noLinks  bool // the channels don't include acknowledge links
		faster   bool // another process renews the link in the same moment
		want     string
	}{
		"first day":            {age: time.Hour, channels: 1, want: "old"},
		"later":                {age: day, channels: 1, want: "new"},
		"later, two channels":  {age: 3 * day, channels: 2, want: "new"},
		"renewed elsewhere":    {age: day, channels: 1, faster: true, want: "new"},
		"without links":        {age: day, channels: 1, noLinks: true},
		"already acknowledged": {age: day, channels: 1, status: domain.AlertStatusAcked},
		"recovery":             {age: day, channels: 1, check: domain.StatusUp},
	} {
		t.Run(name, func(t *testing.T) {
			alerts := &racingAlertRepo{fakeAlertRepo: newFakeAlertRepo()}
			monitorID, status := int64(1), domain.AlertStatusFiring
			if tc.status != "" {
				status = tc.status
			}
			fired := now.Add(-tc.age)
			open := &domain.Alert{MonitorID: 1, OpenMonitorID: &monitorID, Status: status, FiredAt: fired, AckToken: "old", AckTokenExpiresAt: fired.Add(day)}
			if err := alerts.Create(t.Context(), open); err != nil {
				t.Fatal(err)
			}
			if tc.faster {
				alerts.first = func() {
					if _, err := alerts.fakeAlertRepo.RotateAckToken(t.Context(), open.ID, "old", "other", now); err != nil {
						t.Error(err)
					}
				}
			}
			cfg := DefaultDeliveryConsumerConfig()
			cfg.PublicURL = "https://status.example/"
			consumer := NewDeliveryOutboxConsumer(newFakeDeliveryOutboxRepo(), newFakeNotifRepo(), cfg)
			consumer.SetAlertRepository(alerts)
			consumer.now = func() time.Time { return now }
			var links []string
			for id := range tc.channels {
				links = append(links, consumer.resolveAckURL(t.Context(),
					domain.QueuedDelivery{MonitorID: 1, CheckStatus: tc.check, DeliveryIntent: domain.DeliveryIntent{ProbeID: domain.LocalProbeID}},
					&domain.Notification{ID: int64(id + 1), IncludeAckURL: !tc.noLinks}))
			}
			stored, err := alerts.GetByID(t.Context(), open.ID)
			if err != nil {
				t.Fatal(err)
			}
			if (stored.AckToken != "old") != (tc.want == "new") {
				t.Errorf("stored token %q", stored.AckToken)
			}
			for _, link := range links {
				if want := "https://status.example/ack/" + stored.AckToken; tc.want == "" && link != "" || tc.want != "" && link != want {
					t.Errorf("link %q, want one that is %q", link, tc.want)
				}
			}
			if tc.want == "new" && !stored.AckTokenExpiresAt.Equal(now.Add(day)) {
				t.Errorf("the new link ends at %s", stored.AckTokenExpiresAt)
			}
		})
	}
}

type racingAlertRepo struct {
	*fakeAlertRepo
	first func()
}

func (r *racingAlertRepo) RotateAckToken(ctx context.Context, id int64, expected, token string, at time.Time) (*domain.Alert, error) {
	if run := r.first; run != nil {
		r.first = nil
		run()
	}
	return r.fakeAlertRepo.RotateAckToken(ctx, id, expected, token, at)
}

// fullQueue is a probe with a waiting alert whose escalation steps can't be stored.
type fullQueue struct {
	*edgeSourceFake
	*edgeDeliveryFake
	due       []domain.RegionalIncident
	failing   []int64 // monitors
	listErr   error
	committed []int64
	tries     int
}

func (q *fullQueue) ListDueEscalations(context.Context, time.Time, int) ([]domain.RegionalIncident, error) {
	return q.due, q.listErr
}

func (q *fullQueue) CommitEscalationAdvance(_ context.Context, _ int64, i domain.RegionalIncident, _ []domain.DeliveryIntent, _ string, _ time.Time) error {
	q.tries++
	if slices.Contains(q.failing, i.MonitorID) {
		return errors.New("edge telemetry queue is full")
	}
	q.committed = append(q.committed, i.MonitorID)
	q.due = slices.DeleteFunc(slices.Clone(q.due), func(d domain.RegionalIncident) bool { return d.MonitorID == i.MonitorID })
	return nil
}

func TestEdgeDelivery_StuckEscalationHoldsUpNothing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failing   []int64
		listErr   error
		committed []int64
	}{
		{name: "the queue is full", failing: []int64{1, 2}},
		{name: "one step fails", failing: []int64{1}, committed: []int64{2}},
		{name: "the steps can't be read", listErr: errors.New("storage")},
		{name: "nothing fails", committed: []int64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source, config, assignment := edgeServiceFixture()
				policyID, at := int64(30), time.Now().UTC()
				config.Channels[7] = domain.EdgeResolvedChannel{Notification: &domain.Notification{ID: 7, Active: true, Type: "webhook"}, Version: 3}
				config.Policies = map[int64]*domain.EscalationPolicy{policyID: {ID: policyID, Enabled: true, Steps: []domain.EscalationStep{{StepOrder: 1, WaitMinutes: 1, NotificationIDs: []int64{7}}}}}
				config.Assignments = nil
				q := &fullQueue{edgeSourceFake: source, failing: tc.failing, listErr: tc.listErr}
				for id := int64(1); id <= 2; id++ {
					a, monitor := assignment, *assignment.Monitor
					monitor.ID, a.Monitor, a.EscalationPolicyID = id, &monitor, &policyID
					config.Assignments = append(config.Assignments, a)
					incident := domain.RegionalIncident{SourceAlertID: "incident", MonitorID: id, ProbeID: "probe", AssignmentGeneration: 2, Status: domain.AlertStatusFiring, TransitionVersion: 1, StartedAt: at.Add(-2 * time.Minute)}
					domain.ArmAvailabilityEscalation(&incident, config.Policies[policyID], 3, incident.StartedAt)
					q.due = append(q.due, incident)
				}
				source.e.Incident = &q.due[0]
				until := at.Add(time.Hour)
				q.edgeDeliveryFake = &edgeDeliveryFake{config: config, item: domain.QueuedDelivery{DeliveryIntent: domain.DeliveryIntent{DeliveryID: "delivery", ProbeID: "probe", SourceAlertID: "incident", SourceTransitionVersion: 1, NotificationID: 7, NotificationVersion: 3}, MonitorID: 1, AssignmentGeneration: 2, CheckStatus: domain.StatusDown, Status: domain.DeliveryStatusLeased, Attempt: 1, LeaseToken: "claim", LeaseUntil: &until, StartedAt: at.Add(-time.Minute)}}
				svc := NewEdgeDeliveryService(q.edgeDeliveryFake, q.edgeDeliveryFake, q, nil, func(string) (ports.NotificationSender, bool) { return q.edgeDeliveryFake, true })

				stuck := tc.failing != nil || tc.listErr != nil
				_, err := svc.ProcessNext(t.Context(), "probe")
				if (err != nil) != stuck {
					t.Fatalf("first pass: %v", err)
				}
				tries := q.tries
				for range 5 {
					if worked, err := svc.ProcessNext(t.Context(), "probe"); !worked || err != nil {
						t.Fatalf("a waiting alert was held up: %v %v", worked, err)
					}
				}
				if len(q.sent) != 5 {
					t.Fatalf("sent %d waiting alerts, want 5", len(q.sent))
				}
				if q.tries != tries {
					t.Error("the stuck step was tried before every alert")
				}
				if !slices.Equal(q.committed, tc.committed) {
					t.Errorf("stored the steps of monitors %v, want %v", q.committed, tc.committed)
				}
				// It is tried again, and goes on as soon as that works.
				q.failing, q.listErr = nil, nil
				time.Sleep(escalationRetryTime)
				if stuck {
					if worked, err := svc.ProcessNext(t.Context(), "probe"); !worked || err != nil {
						t.Fatalf("retry: %v %v", worked, err)
					}
				}
				if len(q.committed) != 2 {
					t.Errorf("stored the steps of monitors %v in the end", q.committed)
				}
			})
		})
	}
}

// What a checked system answers can hold bytes that no database takes.
func TestCheckResultsWithUnstorableText(t *testing.T) {
	at := time.Now().UTC()
	conditions := []domain.ConditionObservation{{Kind: domain.MonitorConditionStorage, State: domain.ConditionStateError, Message: "a\x00b" + strings.Repeat("界", 4096), ObservedAt: at}}
	result := ports.CheckResult{Status: domain.StatusUp, Message: "\xff\x00", Conditions: conditions,
		Metadata: map[string]string{"tls_not_after": at.AddDate(0, 0, 5).Format(time.RFC3339), "tls_days_remaining": "5", "tls_issuer": "CN=a\x00b"}}
	storable := func(t *testing.T, texts ...string) {
		t.Helper()
		for _, text := range texts {
			// A latin1 database refuses U+FFFD.
			if text == "" || len(text) > 4096 || strings.ContainsAny(text, "\x00\uFFFD") || text != strings.ToValidUTF8(text, "") {
				t.Errorf("can't be stored: %.20q (%d bytes)", text, len(text))
			}
		}
	}
	t.Run("probe", func(t *testing.T) {
		f, config, a := edgeServiceFixture()
		a.Monitor.CertExpiryNotify, a.Monitor.Interval = true, 60
		if _, err := NewEdgeRecordingService(f, f, nil).Record(t.Context(), config, a, result, at); err != nil {
			t.Fatal(err)
		}
		record := f.records[0]
		if record.Certificate == nil || record.Certificate.Certificate == nil {
			t.Fatalf("no certificate alert: %+v", record.Certificate)
		}
		storable(t, record.Observation.Message, record.Observation.TLS.Issuer, record.Observation.Conditions[0].Message, record.Conditions[0].State.Message,
			record.Certificate.Certificate.Issuer, record.Certificate.Certificate.Message)
	})
	t.Run("hub", func(t *testing.T) {
		beats := newFakeHeartbeatRepo()
		if err := NewHeartbeatService(beats, newFakeBus()).Record(t.Context(), &domain.Monitor{ID: 1}, result); err != nil {
			t.Fatal(err)
		}
		last, err := beats.GetLatest(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		storable(t, last.Msg, storableResult(result).Conditions[0].Message)
	})
	if !strings.ContainsRune(conditions[0].Message, 0) {
		t.Error("the caller's result was changed")
	}
}
