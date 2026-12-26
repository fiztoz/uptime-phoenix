package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// --- fakes -----------------------------------------------------------------

type certFakeTLSRepo struct {
	mu    sync.Mutex
	info  map[int64]*ports.TLSInfo
	delay time.Duration // of a write
}

func newCertFakeTLSRepo() *certFakeTLSRepo {
	return &certFakeTLSRepo{info: make(map[int64]*ports.TLSInfo)}
}

func (r *certFakeTLSRepo) Upsert(_ context.Context, info *ports.TLSInfo) error {
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *info
	r.info[info.MonitorID] = &cp
	return nil
}

func (r *certFakeTLSRepo) GetByMonitorID(_ context.Context, monitorID int64) (*ports.TLSInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	info, ok := r.info[monitorID]
	if !ok {
		return nil, ports.ErrNotFound
	}
	cp := *info
	return &cp, nil
}

type certFakeNotifier struct {
	mu    sync.Mutex
	calls []domain.AlertContext
	err   error
}

func (n *certFakeNotifier) DispatchTracked(_ context.Context, _ *domain.Monitor, alert domain.AlertContext) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, alert)
	return n.err == nil, n.err
}

func (n *certFakeNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.calls)
}

func (n *certFakeNotifier) last() domain.AlertContext {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.calls) == 0 {
		return domain.AlertContext{}
	}
	return n.calls[len(n.calls)-1]
}

type certFakeMaint struct {
	active bool
	err    error
}

func (m *certFakeMaint) IsActive(_ context.Context, _ int64) (bool, error) {
	return m.active, m.err
}

func certMeta(days int, notAfter time.Time, issuer string) map[string]string {
	return map[string]string{
		"tls_days_remaining": strconv.Itoa(days),
		"tls_not_after":      notAfter.UTC().Format(time.RFC3339),
		"tls_issuer":         issuer,
	}
}

func testMonitor(notify bool) *domain.Monitor {
	return &domain.Monitor{
		ID:               1,
		Name:             "api",
		Type:             "http",
		CertExpiryNotify: notify,
		Config:           map[string]any{"url": "https://example.com"},
	}
}

// --- tests -----------------------------------------------------------------

func TestCertificateAlert_FirstObservationAt30(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Now().UTC().Add(20 * 24 * time.Hour)

	svc.OnCheck(context.Background(), testMonitor(true), certMeta(20, notAfter, "CN=Test"))

	if notif.count() != 1 {
		t.Fatalf("dispatch count = %d, want 1", notif.count())
	}
	got := notif.last()
	if got.EventKind != domain.AlertEventCertificateExpiry {
		t.Errorf("EventKind = %q, want certificate_expiry", got.EventKind)
	}
	if got.CertThreshold != 30 {
		t.Errorf("CertThreshold = %d, want 30", got.CertThreshold)
	}
	stored, err := tls.GetByMonitorID(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastCertAlertThreshold != 30 {
		t.Errorf("stored threshold = %d, want 30", stored.LastCertAlertThreshold)
	}
}

func TestCertificateAlert_Progression30to14to7(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	m := testMonitor(true)

	svc.OnCheck(context.Background(), m, certMeta(20, notAfter, "CN=Test")) // → 30
	svc.OnCheck(context.Background(), m, certMeta(13, notAfter, "CN=Test")) // → 14
	svc.OnCheck(context.Background(), m, certMeta(6, notAfter, "CN=Test"))  // → 7

	if notif.count() != 3 {
		t.Fatalf("dispatch count = %d, want 3", notif.count())
	}
	want := []int{30, 14, 7}
	for i, thr := range want {
		if notif.calls[i].CertThreshold != thr {
			t.Errorf("call %d threshold = %d, want %d", i, notif.calls[i].CertThreshold, thr)
		}
	}
}

func TestCertificateAlert_DuplicateHeartbeatNoResend(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	m := testMonitor(true)
	meta := certMeta(20, notAfter, "CN=Test")

	svc.OnCheck(context.Background(), m, meta)
	svc.OnCheck(context.Background(), m, meta)
	svc.OnCheck(context.Background(), m, meta)

	if notif.count() != 1 {
		t.Fatalf("dispatch count = %d, want 1 (once-per-threshold)", notif.count())
	}
}

func TestCertificateAlert_RestartUsesPersistedState(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif1 := &certFakeNotifier{}
	svc1 := NewCertificateAlertService(tls, notif1, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	m := testMonitor(true)
	meta := certMeta(20, notAfter, "CN=Test")

	svc1.OnCheck(context.Background(), m, meta)
	if notif1.count() != 1 {
		t.Fatalf("first service count = %d, want 1", notif1.count())
	}

	// Simulate worker restart: new service, same persisted TLS row.
	notif2 := &certFakeNotifier{}
	svc2 := NewCertificateAlertService(tls, notif2, &certFakeMaint{})
	svc2.OnCheck(context.Background(), m, meta)
	if notif2.count() != 0 {
		t.Fatalf("restart service re-sent: count = %d, want 0", notif2.count())
	}
}

func TestCertificateAlert_RenewalResets(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	m := testMonitor(true)
	oldCert := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	newCert := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)

	svc.OnCheck(context.Background(), m, certMeta(20, oldCert, "CN=Old"))
	svc.OnCheck(context.Background(), m, certMeta(20, newCert, "CN=New"))

	if notif.count() != 2 {
		t.Fatalf("dispatch count = %d, want 2 (renewal resets)", notif.count())
	}
}

func TestCertificateAlert_DisabledToggle(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)

	svc.OnCheck(context.Background(), testMonitor(false), certMeta(5, notAfter, "CN=Test"))
	if notif.count() != 0 {
		t.Fatalf("disabled toggle still dispatched: count = %d", notif.count())
	}
}

func TestCertificateAlert_NoTLSMetadata(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})

	svc.OnCheck(context.Background(), testMonitor(true), map[string]string{"other": "x"})
	svc.OnCheck(context.Background(), testMonitor(true), nil)
	if notif.count() != 0 {
		t.Fatalf("no-TLS still dispatched: count = %d", notif.count())
	}
}

func TestCertificateAlert_FirstObservationAt5SendsOnly7(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)

	svc.OnCheck(context.Background(), testMonitor(true), certMeta(5, notAfter, "CN=Test"))
	if notif.count() != 1 {
		t.Fatalf("count = %d, want 1", notif.count())
	}
	if notif.last().CertThreshold != 7 {
		t.Errorf("threshold = %d, want 7", notif.last().CertThreshold)
	}
}

func TestCertificateAlert_MaintenanceSuppressesAndDoesNotMark(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	maint := &certFakeMaint{active: true}
	svc := NewCertificateAlertService(tls, notif, maint)
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	m := testMonitor(true)
	meta := certMeta(20, notAfter, "CN=Test")

	svc.OnCheck(context.Background(), m, meta)
	if notif.count() != 0 {
		t.Fatalf("maintenance still dispatched: count = %d", notif.count())
	}
	// No threshold marked — release maintenance and the next check should fire.
	maint.active = false
	svc.OnCheck(context.Background(), m, meta)
	if notif.count() != 1 {
		t.Fatalf("after maintenance release count = %d, want 1", notif.count())
	}
}

func TestCertificateAlert_ProviderFailureDoesNotMarkSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tls := newCertFakeTLSRepo()
		notif := &certFakeNotifier{err: errors.New("smtp down")}
		svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
		notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
		m := testMonitor(true)
		meta := certMeta(20, notAfter, "CN=Test")

		svc.OnCheck(context.Background(), m, meta)
		// Dispatch was attempted once; state must not be marked so a retry works.
		// Seed empty prior so Get returns not-found or zero threshold.
		if stored, err := tls.GetByMonitorID(context.Background(), 1); err == nil && stored.LastCertAlertThreshold != 0 {
			t.Fatalf("threshold marked after failure: %d", stored.LastCertAlertThreshold)
		}

		notif.err = nil
		svc.OnCheck(context.Background(), m, meta)
		synctest.Wait() // The retry runs outside of the check.
		if notif.count() != 2 {
			t.Fatalf("retry after failure count = %d, want 2 attempts", notif.count())
		}
	})
}

// certHub sends through the real NotificationService. A fake that reports its own
// result hid that a failed send looked like a sent alert.
type certHub struct {
	*fakeNotifRepo
	alerts   *CertificateAlertService
	tls      *certFakeTLSRepo
	channels []string         // the state of every channel
	own      map[int64]string // monitors with a channel of their own instead
	window   bool             // a maintenance window is open
	expiry   time.Time

	mu      sync.Mutex
	tries   []string // the channel of every try, with " failed" if it did not work
	sending int
	most    int // alerts that were being sent at the same moment
}

func newCertHub(channels ...string) *certHub {
	h := &certHub{fakeNotifRepo: newFakeNotifRepo(), tls: newCertFakeTLSRepo(),
		channels: channels, own: map[int64]string{}, expiry: time.Now().UTC().AddDate(0, 0, 20)}
	h.restart()
	return h
}

func (h *certHub) restart() {
	notifications := NewNotificationService(h, nil)
	notifications.RegisterSender(h)
	h.alerts = NewCertificateAlertService(h.tls, notifications, h)
}

func (h *certHub) GetByMonitorID(_ context.Context, monitorID int64) ([]*domain.Notification, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	states := h.channels
	if own, ok := h.own[monitorID]; ok {
		states = []string{own}
	}
	channels := make([]*domain.Notification, 0, len(states))
	for n, state := range states {
		channels = append(channels, &domain.Notification{ID: int64(n + 1), Type: "mock", Active: state != "off", Config: map[string]any{"state": state}})
	}
	return channels, nil
}
func (h *certHub) IsActive(context.Context, int64) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.window, nil
}
func (h *certHub) Type() string                  { return "mock" }
func (h *certHub) Validate(map[string]any) error { return nil }
func (h *certHub) Send(ctx context.Context, config map[string]any, _ domain.AlertContext) error {
	h.mu.Lock()
	h.sending++
	h.most = max(h.most, h.sending)
	h.mu.Unlock()
	state := config["state"].(string)
	switch state {
	case "slow":
		time.Sleep(time.Second)
	case "hanging":
		time.Sleep(10 * time.Second)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sending--
	if ctx.Err() != nil {
		state = "canceled"
	}
	switch state {
	case "panicking":
		panic("provider bug")
	case "failing", "hanging", "canceled":
		h.tries = append(h.tries, state+" failed")
		return errors.New("provider error")
	}
	h.tries = append(h.tries, state)
	return nil
}

// set changes the first channel.
func (h *certHub) set(state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.channels[0] = state
}

// sent counts the tries of channels in this state.
func (h *certHub) sent(state string) (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, try := range h.tries {
		if try == state {
			n++
		}
	}
	return n
}

func (h *certHub) check(monitorID int64, days int) {
	m := testMonitor(true)
	m.ID = monitorID
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // A later try goes on after its check has ended.
	h.alerts.OnCheck(ctx, m, certMeta(days, h.expiry, "CN=Test"))
}

// checkAndWait also waits for another try, which runs outside of the check.
func (h *certHub) checkAndWait(days int) {
	h.check(1, days)
	synctest.Wait()
}

func TestCertificateAlert_UnsentAlertIsTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name, first, then string
		want              []string
	}{
		{"failed send", "failing", "ok", []string{"failing failed", "ok"}},
		{"no active channel", "off", "ok", []string{"ok"}},
		{"sent", "ok", "ok", []string{"ok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newCertHub(tc.first)
				h.checkAndWait(20)
				if tc.first == "off" {
					h.checkAndWait(20)
				}
				h.set(tc.then)
				h.checkAndWait(20)
				h.checkAndWait(20)
				before := slices.Clone(h.tries)
				h.restart()
				h.checkAndWait(20)
				if !slices.Equal(before, tc.want) || !slices.Equal(h.tries, tc.want) {
					t.Fatalf("tries %q, after a restart %q; want %q", before, h.tries, tc.want)
				}
			})
		})
	}
	// Another try would repeat the alert where it has arrived.
	t.Run("one of two channels failed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newCertHub("failing", "ok")
			h.checkAndWait(20)
			h.checkAndWait(20)
			if want := []string{"failing failed", "ok"}; !slices.Equal(h.tries, want) {
				t.Fatalf("tries %q; want %q", h.tries, want)
			}
		})
	})
}

func TestCertificateAlert_FailingProviderIsNotTriedAtEveryCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCertHub("failing")
		// tries checks once a minute and returns the minutes with a try.
		tries := func(days, minutes int) (at []int) {
			for minute := range minutes {
				before := len(h.tries)
				if h.checkAndWait(days); len(h.tries) != before {
					at = append(at, minute)
				}
				time.Sleep(time.Minute)
			}
			return at
		}
		for _, step := range []struct {
			name, state   string
			days, minutes int
			want          []int
		}{
			{"failing", "failing", 20, 120, []int{0, 1, 2, 3, 7, 22, 52, 82, 112}},
			{"next threshold", "failing", 13, 6, []int{0, 1, 2, 3}},
			{"new certificate", "failing", 13, 6, []int{0, 1, 2, 3}},
			{"works again", "ok", 13, 60, []int{1}},
			{"last threshold", "failing", 7, 8, []int{0, 1, 2, 3, 7}},
			{"turned off", "off", 7, 30, nil},
			{"turned on", "failing", 7, 8, []int{0, 1, 2, 3, 7}},
		} {
			if h.set(step.state); step.name == "new certificate" {
				h.expiry = h.expiry.AddDate(0, 0, 1)
			}
			if got := tries(step.days, step.minutes); !slices.Equal(got, step.want) {
				t.Fatalf("%s: tried after %v minutes; want %v", step.name, got, step.want)
			}
		}
	})
}

// round checks the monitors 1 to n at the same moment and returns the longest time that
// one of these checks took. Monitors with the same interval are always checked
// together, for example all that share a certificate.
func (h *certHub) round(n int) time.Duration {
	start, took := time.Now(), make([]time.Duration, n)
	var checks sync.WaitGroup
	for i := range took {
		checks.Go(func() {
			h.check(int64(i+1), 20)
			took[i] = time.Since(start)
		})
	}
	checks.Wait()
	return slices.Max(took)
}

func TestCertificateAlert_MonitorsCheckedTogether(t *testing.T) {
	for _, tc := range []struct {
		name   string
		states []string // of the channel, one for each round of checks
		sent   []int    // after each round
		most   int      // at the same moment, after the first round
	}{
		{"channel works", []string{"slow", "slow"}, []int{40, 40}, 0},
		{"channel works again", []string{"failing", "failing", "slow", "slow"}, []int{0, 0, 40, 40}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newCertHub("")
				for n, state := range tc.states {
					h.set(state)
					h.round(40)
					time.Sleep(time.Hour)
					if sent := h.sent("slow"); sent != tc.sent[n] {
						t.Fatalf("%d alerts sent after round %d; want %d", sent, n+1, tc.sent[n])
					}
					if n == 0 {
						h.most = 0
					}
				}
				if h.most != tc.most {
					t.Fatalf("%d alerts were sent at the same moment; want %d", h.most, tc.most)
				}
			})
		})
	}
}

// Checks wait for the first try of an alert, but not for later ones: the scheduler has
// only a few check slots. An alert for another channel gets its turn in between, even
// if the broken one always has alerts in line.
func TestCertificateAlert_HangingChannel(t *testing.T) {
	for _, tc := range []struct {
		broken   int
		interval time.Duration
	}{{1, time.Hour}, {7, 5 * time.Minute}, {35, time.Minute}, {200, 5 * time.Minute}} {
		t.Run(fmt.Sprintf("%d monitors every %s", tc.broken, tc.interval), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(time.Hour) // The last tries must end.
				h := newCertHub("hanging")
				other := int64(tc.broken + 1)
				h.own[other] = "failing"
				h.round(tc.broken)
				h.check(other, 20)
				h.mu.Lock()
				h.own[other] = "ok"
				h.mu.Unlock()
				start := time.Now()
				for time.Since(start) < 6*time.Hour {
					time.Sleep(tc.interval)
					if took := h.round(tc.broken); took != 0 {
						t.Fatalf("a check took %s after %s", took, time.Since(start))
					}
					h.check(other, 20) // The alerts for the broken channel are always first.
					// Every other alert may be tried once before it.
					late := time.Since(start) > 2*tc.interval+time.Duration(tc.broken)*10*time.Second
					if sent := h.sent("ok"); sent > 1 || late && sent == 0 {
						t.Fatalf("the other channel got %d alerts after %s; want 1", sent, time.Since(start))
					}
				}
			})
		})
	}
}

// An alert in line is only sent if it is still due when its turn comes.
func TestCertificateAlert_InLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(h *certHub)
		want int
	}{
		{"still due", func(h *certHub) { h.check(2, 20) }, 1},
		{"no other check yet", func(*certHub) {}, 1},
		{"renewed", func(h *certHub) { h.check(2, 200) }, 0},
		{"site down", func(h *certHub) {
			h.alerts.OnCheck(context.Background(), &domain.Monitor{ID: 2, CertExpiryNotify: true}, nil)
		}, 0},
		{"alerts turned off", func(h *certHub) {
			h.alerts.OnCheck(context.Background(), &domain.Monitor{ID: 2}, certMeta(20, h.expiry, "CN=Test"))
		}, 0},
		{"maintenance", func(h *certHub) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.window = true
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newCertHub("hanging")
				h.own[2] = "failing"
				h.round(2)
				h.own[2] = "ok"
				h.check(1, 20)
				synctest.Wait() // This try takes 10 seconds.
				h.check(2, 20)
				time.Sleep(time.Second)
				tc.then(h)
				time.Sleep(time.Minute)
				if sent := h.sent("ok"); sent != tc.want {
					t.Fatalf("%d alerts sent; want %d", sent, tc.want)
				}
			})
		})
	}
}

// The scheduler survives a bug in a provider, and so must the tries outside of it.
func TestCertificateAlert_PanicInARetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCertHub("failing")
		h.checkAndWait(20)
		h.set("panicking")
		h.checkAndWait(20)
		h.set("ok")
		h.checkAndWait(20)
		if sent := h.sent("ok"); sent != 1 {
			t.Fatalf("%d alerts sent after a panic; want 1", sent)
		}
	})
}

func TestCertificateAlert_OverlappingChecksSendOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCertHub("slow")
		var checks sync.WaitGroup
		for range 3 {
			checks.Go(func() { h.check(1, 20) })
		}
		checks.Wait()
		h.check(1, 20)
		if want := []string{"slow"}; !slices.Equal(h.tries, want) {
			t.Fatalf("tries %q; want %q", h.tries, want)
		}
	})
	// The alert is sent after a second and stored after another one.
	t.Run("with a later try", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			defer time.Sleep(time.Hour) // The last tries must end.
			h := newCertHub("failing")
			h.checkAndWait(20)
			h.set("slow")
			h.tls.delay = time.Second
			for range 6 {
				h.check(1, 20)
				time.Sleep(500 * time.Millisecond)
			}
			if want := []string{"failing failed", "slow"}; !slices.Equal(h.tries, want) {
				t.Fatalf("tries %q; want %q", h.tries, want)
			}
		})
	})
}

func TestCertificateAlert_Above30NoAlert(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)

	svc.OnCheck(context.Background(), testMonitor(true), certMeta(45, notAfter, "CN=Test"))
	if notif.count() != 0 {
		t.Fatalf("above-threshold alert count = %d, want 0", notif.count())
	}
}

func TestMostUrgentThreshold(t *testing.T) {
	cases := []struct {
		days int
		want int
		ok   bool
	}{
		{45, 0, false},
		{30, 30, true},
		{20, 30, true},
		{14, 14, true},
		{13, 14, true},
		{7, 7, true},
		{5, 7, true},
		{0, 7, true},
	}
	for _, tc := range cases {
		got, ok := mostUrgentThreshold(tc.days)
		if ok != tc.ok || got != tc.want {
			t.Errorf("mostUrgentThreshold(%d) = (%d, %v), want (%d, %v)", tc.days, got, ok, tc.want, tc.ok)
		}
	}
}

// Mutation-style check: once-per-threshold must break if the guard is removed.
func TestCertificateAlert_OncePerThresholdMutationGuard(t *testing.T) {
	tls := newCertFakeTLSRepo()
	notif := &certFakeNotifier{}
	svc := NewCertificateAlertService(tls, notif, &certFakeMaint{})
	notAfter := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	m := testMonitor(true)
	meta := certMeta(20, notAfter, "CN=Test")

	for i := 0; i < 5; i++ {
		svc.OnCheck(context.Background(), m, meta)
	}
	if notif.count() != 1 {
		t.Fatalf("once-per-threshold mutation: count = %d, want 1", notif.count())
	}
}
