package services

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// hookMailer fails like a real connection when its context has ended, and calls
// before ahead of every mail.
type hookMailer struct {
	subFakeMailer
	before func(ctx context.Context)
}

func (m *hookMailer) Send(ctx context.Context, config map[string]any, msg ports.EmailMessage) error {
	if m.before != nil {
		m.before(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.subFakeMailer.Send(ctx, config, msg)
}

func subscribedPage(t *testing.T, mailer ports.TransactionalEmailSender, subscribers int) (*SubscriptionService, *domain.StatusPage) {
	t.Helper()
	pages, subs, notifs := newSubFakePageRepo(), newSubFakeSubRepo(), &subFakeNotifRepo{}
	sp := seedSMTPPage(pages, subs, notifs)
	subs.pageMon[sp.ID] = []int64{1}
	now := time.Now().UTC()
	for i := range subscribers {
		sub := &domain.StatusPageSubscriber{StatusPageID: sp.ID, Email: fmt.Sprintf("fan%d@out.test", i), Active: true, ConfirmedAt: &now}
		if err := subs.Create(t.Context(), sub); err != nil {
			t.Fatal(err)
		}
	}
	return NewSubscriptionService(pages, subs, notifs, newSubFakeTokens(), mailer, &subFakePasswords{}, "https://status.example.com"), sp
}

// The browser of the administrator goes away while the first mail is sent.
func TestSubscriberMailGoesOnWithoutTheRequest(t *testing.T) {
	type send func(context.Context, *SubscriptionService, *domain.StatusPage) error
	for name, notify := range map[string]send{
		"incident created": func(ctx context.Context, svc *SubscriptionService, sp *domain.StatusPage) error {
			return svc.NotifyIncidentCreated(ctx, &domain.Incident{ID: 1, StatusPageID: sp.ID, Title: "Down", Active: true})
		},
		"incident resolved": func(ctx context.Context, svc *SubscriptionService, sp *domain.StatusPage) error {
			return svc.NotifyIncidentResolved(ctx, &domain.Incident{ID: 1, StatusPageID: sp.ID, Title: "Down"})
		},
		"incident update": func(ctx context.Context, svc *SubscriptionService, sp *domain.StatusPage) error {
			return svc.NotifyIncidentUpdated(ctx, &domain.Incident{ID: 1, StatusPageID: sp.ID, Title: "Down"}, &domain.IncidentUpdate{ID: 2, Status: domain.IncidentStatusIdentified})
		},
		"maintenance": func(ctx context.Context, svc *SubscriptionService, _ *domain.StatusPage) error {
			return svc.NotifyMaintenanceScheduled(ctx, &domain.MaintenanceWindow{Title: "Update", Strategy: "single"}, []int64{1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			mailer := &hookMailer{before: func(context.Context) { leave() }}
			svc, sp := subscribedPage(t, mailer, 3)
			if err := notify(ctx, svc, sp); err != nil {
				t.Fatal(err)
			}
			waitForMail(svc)
			if mailer.count() != 3 {
				t.Fatalf("sent %d of 3 mails", mailer.count())
			}
		})
	}
}

// A handler changes its incident again while the first mail still waits.
func TestSubscriberMailsOfAPageKeepTheirOrder(t *testing.T) {
	release := make(chan struct{})
	mailer := &hookMailer{before: func(context.Context) { <-release }}
	svc, sp := subscribedPage(t, mailer, 2)
	inc := &domain.Incident{ID: 1, StatusPageID: sp.ID, Title: "First", Active: true}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = svc.NotifyIncidentCreated(t.Context(), inc)
		inc.Title, inc.Active = "Second", false
		_ = svc.NotifyIncidentResolved(t.Context(), inc)
	}()
	select {
	case <-done: // the request does not wait for the mail server
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the request waited for the mail server")
	}
	close(release)
	waitForMail(svc)
	got := make([]string, 0, len(mailer.sent))
	for _, mail := range mailer.sent {
		got = append(got, mail.Subject)
	}
	want := "[Acme Status] Incident: First,[Acme Status] Incident: First,[Acme Status] Resolved: Second,[Acme Status] Resolved: Second"
	if strings.Join(got, ",") != want {
		t.Fatalf("mails = %q", got)
	}
}

func TestSubscriberMailStopsAtShutdown(t *testing.T) {
	type closer interface{ Close(context.Context) error }
	started := make(chan struct{}, 3)
	mailer := &hookMailer{before: func(ctx context.Context) {
		started <- struct{}{}
		<-ctx.Done()
	}}
	svc, sp := subscribedPage(t, mailer, 3)
	shutdown, ok := any(svc).(closer)
	if !ok {
		t.Fatal("mail cannot be ended at shutdown")
	}
	inc := &domain.Incident{ID: 1, StatusPageID: sp.ID, Title: "Down", Active: true}
	if err := svc.NotifyIncidentCreated(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := shutdown.Close(ctx); err == nil {
		t.Fatal("mail that was cut off is not reported")
	}
	if len(started) != 0 || mailer.count() != 0 {
		t.Fatalf("mail went on after the shutdown: %d started, %d sent", len(started), mailer.count())
	}
	if err := svc.NotifyIncidentCreated(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	if err := shutdown.Close(t.Context()); err != nil || len(started) != 0 {
		t.Fatalf("a closed service still sends: %v", err)
	}
}

func TestShutdownWaitsForSubscriberMail(t *testing.T) {
	mailer := &hookMailer{before: func(context.Context) { time.Sleep(5 * time.Millisecond) }}
	svc, sp := subscribedPage(t, mailer, 3)
	_ = svc.NotifyIncidentCreated(t.Context(), &domain.Incident{ID: 1, StatusPageID: sp.ID, Title: "Down", Active: true})
	if c, ok := any(svc).(interface{ Close(context.Context) error }); ok {
		if err := c.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if mailer.count() != 3 {
		t.Fatalf("sent %d of 3 mails before the shutdown", mailer.count())
	}
}

func TestMaintenanceMailSaysWhen(t *testing.T) {
	start := time.Date(2027, 1, 12, 18, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		window domain.MaintenanceWindow
		want   []string
	}{
		{"UTC", domain.MaintenanceWindow{Strategy: "single", StartDate: start, EndDate: start.Add(2 * time.Hour), Timezone: "UTC"},
			[]string{"Start: Tue, 12 Jan 2027 18:30 (UTC)", "End: Tue, 12 Jan 2027 20:30 (UTC)"}},
		{"zone of the window", domain.MaintenanceWindow{Strategy: "single", StartDate: start, EndDate: start.Add(2 * time.Hour), Timezone: "Asia/Bangkok"},
			[]string{"Start: Wed, 13 Jan 2027 01:30 (Asia/Bangkok, UTC+07:00)", "End: Wed, 13 Jan 2027 03:30 (Asia/Bangkok, UTC+07:00)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mailer := &hookMailer{}
			svc, _ := subscribedPage(t, mailer, 1)
			tc.window.Title = "Update"
			if err := svc.NotifyMaintenanceScheduled(t.Context(), &tc.window, []int64{1}); err != nil {
				t.Fatal(err)
			}
			waitForMail(svc)
			mail := mailer.last()
			if mail == nil {
				t.Fatal("no mail was sent")
			}
			for _, want := range tc.want {
				if !strings.Contains(mail.Text, want+"\n") || !strings.Contains(mail.HTML, want) {
					t.Errorf("mail misses %q:\n%s\n%s", want, mail.Text, mail.HTML)
				}
			}
		})
	}
}
