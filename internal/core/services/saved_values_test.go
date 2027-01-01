package services

import (
	"context"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestOnlyANewScheduleIsAnnounced(t *testing.T) {
	start := time.Date(2027, 1, 12, 18, 30, 0, 0, time.UTC)
	single := domain.MaintenanceWindow{ID: 1, Title: "Update", Active: true, Strategy: "single", StartDate: start, EndDate: start.Add(time.Hour), Timezone: "UTC"}
	cron := domain.MaintenanceWindow{ID: 1, Title: "Update", Active: true, Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60, Timezone: "UTC"}
	for _, tc := range []struct {
		name   string
		before domain.MaintenanceWindow
		change func(*domain.MaintenanceWindow)
		want   int
	}{
		{"title and text", single, func(w *domain.MaintenanceWindow) { w.Title, w.Description = "New title", "New text" }, 0},
		{"fraction of a second", single, func(w *domain.MaintenanceWindow) { w.StartDate = w.StartDate.Add(time.Millisecond) }, 0},
		{"zone that a fixed window does not use", single, func(w *domain.MaintenanceWindow) { w.Timezone = "Asia/Bangkok" }, 0},
		{"switched off", single, func(w *domain.MaintenanceWindow) { w.Active = false }, 0},
		{"moved while off", single, func(w *domain.MaintenanceWindow) { w.Active, w.StartDate = false, start.Add(time.Minute) }, 0},
		{"new start", single, func(w *domain.MaintenanceWindow) { w.StartDate = start.Add(time.Minute) }, 1},
		{"new end", single, func(w *domain.MaintenanceWindow) { w.EndDate = start.Add(2 * time.Hour) }, 1},
		{"made recurring", single, func(w *domain.MaintenanceWindow) { *w = cron }, 1},
		{"recurring title", cron, func(w *domain.MaintenanceWindow) { w.Title = "New title" }, 0},
		{"new expression", cron, func(w *domain.MaintenanceWindow) { w.CronExpr = "0 3 * * *" }, 1},
		{"new duration", cron, func(w *domain.MaintenanceWindow) { w.Duration = 90 }, 1},
		{"new zone", cron, func(w *domain.MaintenanceWindow) { w.Timezone = "Asia/Bangkok" }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			announced := 0
			svc := NewMaintenanceService(&fakeMaintRepo{windows: map[int64]*domain.MaintenanceWindow{}}, &fakeMaintLinkRepo{}, &fakeCronEval{})
			svc.SetAnnouncementNotifier(announceFunc(func(context.Context, *domain.MaintenanceWindow, []int64) error {
				announced++
				return nil
			}))
			save := func(before, after *domain.MaintenanceWindow) {
				type rescheduler interface {
					NotifyRescheduled(context.Context, *domain.MaintenanceWindow, *domain.MaintenanceWindow, []int64)
				}
				if s, ok := any(svc).(rescheduler); ok {
					s.NotifyRescheduled(t.Context(), before, after, []int64{1})
				} else {
					svc.NotifyScheduled(t.Context(), after, []int64{1})
				}
			}
			after := tc.before
			tc.change(&after)
			save(&tc.before, &after)
			if announced != tc.want {
				t.Fatalf("announced %d times, want %d", announced, tc.want)
			}
			off, on := tc.before, tc.before
			off.Active, announced = false, 0
			if save(&off, &on); announced != 1 {
				t.Fatalf("switching on announced %d times", announced)
			}
		})
	}
}

func TestPermissionsOfAnInactiveUserCanBeChanged(t *testing.T) {
	h := newAccessHarness(t)
	ctx := context.Background()
	member := &domain.User{Username: "new colleague"}
	if err := h.users.Create(ctx, member); err != nil {
		t.Fatal(err)
	}
	monitor := h.addMonitor(t, "m1", nil)
	if err := h.svc.SetPermissions(ctx, member.ID, []int64{monitor}, nil); err != nil {
		t.Fatalf("set the permissions of an inactive user: %v", err)
	}
	if got, _, err := h.svc.ListPermissions(ctx, member.ID); err != nil || len(got) != 1 || got[0] != monitor {
		t.Fatalf("permissions = %v, %v", got, err)
	}
	// The grant does not let an inactive account see anything.
	if visible, err := h.svc.CanViewMonitor(ctx, member.ID, monitor); err == nil && visible {
		t.Fatal("an inactive user sees a monitor")
	}
	if err := h.svc.SetPermissions(ctx, member.ID+100, nil, nil); !isNotFound(err) {
		t.Fatalf("permissions of an unknown user: %v", err)
	}
}

type configPages struct{ *subFakePageRepo }

func (r configPages) Update(_ context.Context, sp *domain.StatusPage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *sp
	r.byID[sp.ID], r.bySlug[sp.Slug] = &cp, &cp
	return nil
}

func TestConfigFileDecidesTheBrandingOfAPage(t *testing.T) {
	pages := configPages{newSubFakePageRepo()}
	svc := NewConfigService(memory.NewConfigKeyRepo(), nil, nil, nil, nil, nil, nil, nil, nil, pages, nil, nil, nil, nil)
	hidden, shown := false, true
	for _, step := range []struct {
		name   string
		value  *bool
		action ConfigChangeAction
		want   bool
	}{
		{"created without a choice", nil, ConfigActionCreate, true},
		{"switched off", &hidden, ConfigActionUpdate, false},
		{"updated without a choice", nil, ConfigActionUpdate, false},
		{"switched on", &shown, ConfigActionUpdate, true},
	} {
		doc := ConfigStatusPage{Key: "page", Slug: "page", Title: "Page", ShowPoweredBy: step.value}
		if err := svc.applyStatusPage(t.Context(), doc, step.action); err != nil {
			t.Fatal(err)
		}
		page, err := pages.GetBySlug(t.Context(), "page")
		if err != nil || page.ShowPoweredBy != step.want {
			t.Fatalf("%s: shown=%t, want %t (%v)", step.name, page.ShowPoweredBy, step.want, err)
		}
		if opposite := !step.want; svc.statusPageEqual(page, ConfigStatusPage{
			Slug: "page", Title: "Page", DashboardStyle: page.DashboardStyle, Published: &page.Published, ShowPoweredBy: &opposite,
		}) {
			t.Fatalf("%s: a changed choice is not seen", step.name)
		}
	}
}
