package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// TestOperativeProviderLifecycle executes the production provider services,
// rather than treating a repository grant as a completed external request.
func TestOperativeProviderLifecycle(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for _, mode := range []domain.AlertDelivery{domain.AlertDeliveryAggregate, domain.AlertDeliveryBoth} {
				t.Run(string(mode), func(t *testing.T) {
					o := newOperativeFixture(t, engine, mode, 1, true)
					o.p.consumer.SetProviderAuthority(o.store, o.store)
					driveOperativeActive(t, o)
					sender := &reviewSender{}
					service, err := services.NewOperativeDeliveryService(o.store, o.store, o.store, operativeOwner, true, func(string) (ports.NotificationSender, bool) { return sender, true })
					if err != nil {
						t.Fatal(err)
					}
					o.record(t, domain.StatusDown)
					o.p.send(t)
					regional := 0
					if mode == domain.AlertDeliveryBoth {
						regional = 1
					}
					if len(o.p.sender.alerts) != regional {
						t.Fatalf("regional sends = %d, want %d", len(o.p.sender.alerts), regional)
					}
					if got := o.run(t, true); !got.Changed {
						t.Fatal("fresh DOWN did not admit operative work")
					}
					if worked, err := service.ProcessNext(t.Context()); err != nil || !worked {
						t.Fatal("aggregate DOWN send", worked, err)
					}
					if len(sender.alerts) != 1 || sender.alerts[0].Status != domain.StatusDown || sender.alerts[0].DeliveryScope != domain.IncidentScopeAggregate {
						t.Fatal("wrong aggregate DOWN provider context")
					}
					for _, attempt := range o.attempts(t) {
						if attempt.State != string(domain.ProviderAttemptSucceeded) {
							t.Fatal("provider return did not complete exact grant", attempt.State)
						}
					}
					o.record(t, domain.StatusUp)
					o.p.send(t)
					if got := o.run(t, true); !got.Changed {
						t.Fatal("fresh UP did not admit recovery")
					}
					if worked, err := service.ProcessNext(t.Context()); err != nil || !worked {
						t.Fatal("aggregate recovery send", worked, err)
					}
					if len(sender.alerts) != 2 || sender.alerts[1].Status != domain.StatusUp {
						t.Fatal("recovery was rendered as DOWN")
					}
					if got := o.drain(t); got.Phase != "released" {
						t.Fatal("completed provider work did not permit safe drain", got.Phase)
					}
				})
			}
			// A provider error is ambiguous forever. Drain used to wait on it,
			// leaving every member held and aggregate paging stopped: the
			// monitor paged nobody (#211). It resumes once nothing can still run.
			t.Run("ProviderErrorDoesNotBlockDrain", func(t *testing.T) {
				o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 1, true)
				driveOperativeActive(t, o)
				sender := &reviewSender{err: context.DeadlineExceeded}
				service, err := services.NewOperativeDeliveryService(o.store, o.store, o.store, operativeOwner, true, func(string) (ports.NotificationSender, bool) { return sender, true })
				if err != nil {
					t.Fatal(err)
				}
				o.record(t, domain.StatusDown)
				o.run(t, true)
				if worked, err := service.ProcessNext(t.Context()); err != nil || !worked {
					t.Fatal(worked, err)
				}
				if len(o.attempts(t)) != 1 || o.attempts(t)[0].State != string(domain.ProviderAttemptAmbiguous) {
					t.Fatal("provider error manufactured completion")
				}
				if got := o.drain(t); got.Phase != "released" || o.gateCount(t, "held") != 0 {
					t.Fatal("an ambiguous send held regional paging", got.Phase)
				}
				if attempts := o.attempts(t); len(attempts) != 1 || attempts[0].State != string(domain.ProviderAttemptAmbiguous) {
					t.Fatal("drain rewrote the ambiguous attempt", attempts)
				}
			})
			t.Run("BusyQuiesceKeepsRegionalPaging", func(t *testing.T) { testBusyQuiesceKeepsRegionalPaging(t, engine) })
			t.Run("AmbiguousSendDoesNotRefuseQuiesce", func(t *testing.T) { testAmbiguousSendDoesNotRefuseQuiesce(t, engine) })
			for _, mode := range []domain.AlertDelivery{domain.AlertDeliveryRegional, domain.AlertDeliveryAggregate, domain.AlertDeliveryBoth} {
				t.Run("WebhookScopes/"+string(mode), func(t *testing.T) { testWebhookScopes(t, engine, mode) })
			}
		})
	}
}

// Exercise both delivery workers against one real HTTP receiver. A successful
// outbox claim alone cannot show which scopes a channel actually received.
func testWebhookScopes(t *testing.T, engine string, mode domain.AlertDelivery) {
	type page struct {
		Scope    domain.IncidentScope `json:"delivery_scope"`
		Incident string               `json:"source_alert_id"`
		Severity string               `json:"severity"`
		Probe    *struct{ ID string } `json:"probe"`
	}
	inbox := make(chan page, 16)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p page
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("invalid webhook payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case inbox <- p:
		default:
			t.Error("too many webhook deliveries")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(sink.Close)

	o := newOperativeFixture(t, engine, "", 1, false)
	ctx := t.Context()
	links, err := o.p.repos.MonitorNotificationRepo.ListByMonitor(ctx, o.p.monitor.ID)
	if err != nil || len(links) != 1 {
		t.Fatalf("channel links: got %d, error %v", len(links), err)
	}
	channel, err := o.p.repos.NotificationRepo.GetByID(ctx, links[0].NotificationID)
	if err != nil {
		t.Fatal(err)
	}
	channel.Config = map[string]any{"url": sink.URL}
	if err := o.p.repos.NotificationRepo.Update(ctx, channel); err != nil {
		t.Fatal(err)
	}
	replaceBindingMode(t, o.p.f, o.p.monitor.ID, 1, domain.LocalProbeID, mode)
	active, err := refreshService(t, o.p.f, o.p.f.db).Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.p.active.(ports.LocalDeliveryPreparationRoundReconciler).ReconcileLocalDeliveryPreparationRounds(ctx, *active); err != nil {
		t.Fatal(err)
	}
	if mode != domain.AlertDeliveryRegional {
		driveOperativeActive(t, o)
	}
	o.p.consumer.SetProviderAuthority(o.store, o.store)
	o.p.consumer.RegisterSender(notifier.WebhookSender{})
	service, err := services.NewOperativeDeliveryService(o.store, o.store, o.store, operativeOwner, true, notifier.Get)
	if err != nil {
		t.Fatal(err)
	}
	scopes := map[domain.AlertDelivery][]domain.IncidentScope{
		domain.AlertDeliveryRegional:  {domain.IncidentScopeRegional},
		domain.AlertDeliveryAggregate: {domain.IncidentScopeAggregate},
		domain.AlertDeliveryBoth:      {domain.IncidentScopeAggregate, domain.IncidentScopeRegional},
	}[mode]
	incidents := make(map[domain.IncidentScope]string)
	for _, status := range []domain.Status{domain.StatusDown, domain.StatusUp} {
		o.record(t, status)
		o.p.send(t)
		if mode == domain.AlertDeliveryRegional {
			if _, err := service.ReconcileBatch(ctx); err != nil {
				t.Fatal(err)
			}
		} else {
			o.run(t, true)
		}
		worked, err := service.ProcessNext(ctx)
		if err != nil || worked != slices.Contains(scopes, domain.IncidentScopeAggregate) {
			t.Fatalf("%s aggregate work: %t, error %v", status, worked, err)
		}
		o.p.send(t)
		if extra, err := service.ProcessNext(ctx); err != nil || extra {
			t.Fatalf("%s extra aggregate work: %t, error %v", status, extra, err)
		}

		var received []domain.IncidentScope
		for len(inbox) > 0 {
			p := <-inbox
			received = append(received, p.Scope)
			if p.Incident == "" || p.Severity != status.String() {
				t.Fatalf("%s received wrong severity or empty incident: %+v", status, p)
			}
			if p.Scope == domain.IncidentScopeRegional && (p.Probe == nil || p.Probe.ID != domain.LocalProbeID) ||
				p.Scope == domain.IncidentScopeAggregate && p.Probe != nil {
				t.Fatalf("%s received mismatched probe for %s: %+v", status, p.Scope, p.Probe)
			}
			if status == domain.StatusDown {
				if p.Scope == domain.IncidentScopeRegional {
					alert, err := o.p.repos.AlertRepo.GetOpenByMonitorID(ctx, o.p.monitor.ID)
					if err != nil {
						t.Fatal(err)
					}
					if p.Incident != alert.SourceAlertID {
						t.Fatalf("regional webhook incident %q, want %q", p.Incident, alert.SourceAlertID)
					}
				}
				incidents[p.Scope] = p.Incident
			} else if incidents[p.Scope] != p.Incident {
				t.Fatalf("%s recovery incident = %s, want %s", p.Scope, p.Incident, incidents[p.Scope])
			}
		}
		slices.Sort(received)
		if !slices.Equal(received, scopes) {
			t.Fatalf("%s received scopes %v, want %v", status, received, scopes)
		}
	}
	if mode == domain.AlertDeliveryBoth && incidents[domain.IncidentScopeRegional] == incidents[domain.IncidentScopeAggregate] {
		t.Fatal("aggregate and regional pages shared one incident identity")
	}
}

// testBusyQuiesceKeepsRegionalPaging reproduces issue #191 on the hub-local
// source through the production heartbeat, outbox consumer, provider journal
// and cutover coordinator: a send is still in progress, so the aggregate
// cutover's quiesce is refused busy and rearmed. The monitor must keep its
// regional page path meanwhile — before the fix the refusal kept the aggregate
// hold and the next DOWN paged nobody. Once the send's budget passes, the same
// barrier quiesces (#211).
func testBusyQuiesceKeepsRegionalPaging(t *testing.T, engine string) {
	o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 1, true)
	o.p.consumer.SetProviderAuthority(o.store, o.store)
	at := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := o.p.f.db.ExecContext(t.Context(), "INSERT INTO operative_provider_attempts (attempt_id,scope,monitor_id,probe_id,delivery_id,claim_attempt,notification_id,budget_until,state,created_at) VALUES (?,'source',?,'local',?,1,0,?,'in_flight',?)",
		uuid.NewString(), o.p.monitor.ID, uuid.NewString(), at.Add(time.Hour), at); err != nil {
		t.Fatal(err)
	}

	if got := o.run(t, true); got.Phase != "quiescing" {
		t.Fatalf("barrier did not reach quiescing: %+v", got)
	}
	if log := o.quiesceLog(t); len(log) != 1 || log[0].Status != "rejected" || log[0].Code != "delivery_provider_busy" {
		t.Fatalf("local refusal = %+v, want rejected delivery_provider_busy", log)
	}
	if o.suppressed(t) || o.gateCount(t, "held") != 0 {
		t.Fatal("a refused quiesce engaged the aggregate source hold")
	}
	o.record(t, domain.StatusDown)
	o.p.send(t)

	// The coordinator rearms the same barrier with a new immutable command; the
	// send still in progress refuses it again, and it still must not hold.
	backdateQuiesceOutcomes(t, o.p.f.db)
	if got := o.run(t, true); got.Phase != "quiescing" || !got.Changed {
		t.Fatalf("busy refusal did not rearm: %+v", got)
	}
	if log := o.quiesceLog(t); len(log) != 2 || log[1].Code != "delivery_provider_busy" {
		t.Fatalf("rearmed quiesce = %+v, want a second busy refusal", log)
	}
	if o.suppressed(t) || o.gateCount(t, "held") != 0 {
		t.Fatal("a rearmed refused quiesce engaged the aggregate source hold")
	}
	o.record(t, domain.StatusUp)
	o.p.send(t)
	if sent := o.p.sender.alerts; len(sent) != 2 || sent[0].Status != domain.StatusDown || sent[1].Status != domain.StatusUp {
		t.Fatalf("regional pages after a refused quiesce = %d, want DOWN then recovery", len(sent))
	}

	// The send never completes and its budget passes: it crashed. Waiting
	// longer can never resolve it, so the next quiesce succeeds.
	if _, err := o.p.f.db.ExecContext(t.Context(), "UPDATE operative_provider_attempts SET budget_until = ? WHERE state = 'in_flight'", at.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	backdateQuiesceOutcomes(t, o.p.f.db)
	for i := 0; i < 3 && o.gateCount(t, "held") == 0; i++ {
		o.run(t, true)
	}
	if !o.suppressed(t) {
		t.Fatalf("an expired in_flight send refused quiesce forever: %+v", o.quiesceLog(t))
	}
	inFlight := 0
	for _, attempt := range o.attempts(t) {
		if attempt.State == string(domain.ProviderAttemptInFlight) {
			inFlight++
		}
	}
	if inFlight != 1 {
		t.Fatalf("the crashed send's journal row was rewritten: %d in_flight", inFlight)
	}
}

// testAmbiguousSendDoesNotRefuseQuiesce: a failed regional send is ambiguous
// forever, and used to refuse every quiesce as busy, so the monitor could never
// cut over again (#211). It has already returned, so it blocks nothing.
func testAmbiguousSendDoesNotRefuseQuiesce(t *testing.T, engine string) {
	o := newOperativeFixture(t, engine, domain.AlertDeliveryAggregate, 1, true)
	o.p.consumer.SetProviderAuthority(o.store, o.store)
	o.p.sender.err = errors.New("dial tcp 203.0.113.7:443: connect: connection refused")
	o.record(t, domain.StatusDown)
	o.p.send(t)
	if attempts := o.attempts(t); len(attempts) != 1 || attempts[0].State != string(domain.ProviderAttemptAmbiguous) {
		t.Fatal("failed regional send did not leave one ambiguous attempt", attempts)
	}
	if got := o.run(t, true); got.Phase != "quiescing" {
		t.Fatalf("barrier did not reach quiescing: %+v", got)
	}
	if log := o.quiesceLog(t); len(log) != 1 || log[0].Status != "applied" {
		t.Fatalf("a past ambiguous send refused quiesce: %+v", log)
	}
	if !o.suppressed(t) {
		t.Fatal("a successful quiesce did not engage the aggregate source hold")
	}
	if attempts := o.attempts(t); len(attempts) != 1 || attempts[0].State != string(domain.ProviderAttemptAmbiguous) {
		t.Fatal("quiesce rewrote the ambiguous attempt", attempts)
	}
}
