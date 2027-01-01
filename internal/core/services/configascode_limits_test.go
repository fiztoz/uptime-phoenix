package services_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/memory"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// cfgPages stores like the SQL model: an unset theme gets the column default
// and the dashboard style is normalized.
type cfgPages struct {
	cfgNilSP
	rows    map[int64]*domain.StatusPage
	next    int64
	updates int
}

func (r *cfgPages) put(sp *domain.StatusPage) {
	cp := *sp
	cp.DashboardStyle = domain.NormalizeDashboardStyle(cp.DashboardStyle)
	if cp.Theme == "" {
		cp.Theme = "light"
	}
	r.rows[sp.ID] = &cp
}

func (r *cfgPages) Create(_ context.Context, sp *domain.StatusPage) error {
	r.next++
	sp.ID = r.next
	r.put(sp)
	return nil
}

func (r *cfgPages) Update(_ context.Context, sp *domain.StatusPage) error {
	r.updates++
	r.put(sp)
	return nil
}

func (r *cfgPages) GetByID(_ context.Context, id int64) (*domain.StatusPage, error) {
	if sp, ok := r.rows[id]; ok {
		cp := *sp
		return &cp, nil
	}
	return nil, ports.ErrNotFound
}

type cfgWindows struct {
	cfgNilMaint
	rows map[int64]*domain.MaintenanceWindow
	next int64
}

func (r *cfgWindows) Create(_ context.Context, mw *domain.MaintenanceWindow) error {
	r.next++
	mw.ID = r.next
	cp := *mw
	r.rows[mw.ID] = &cp
	return nil
}

func (r *cfgWindows) GetByID(_ context.Context, id int64) (*domain.MaintenanceWindow, error) {
	if mw, ok := r.rows[id]; ok {
		cp := *mw
		return &cp, nil
	}
	return nil, ports.ErrNotFound
}

// cfgCron knows one schedule.
type cfgCron struct{}

func (*cfgCron) IsWindowActive(string, int, time.Time, *time.Location) bool { return false }
func (*cfgCron) StartsWithin(string, time.Time, time.Time, *time.Location) bool {
	return false
}
func (*cfgCron) StartsEver(expr string, _ time.Time, _ *time.Location) bool {
	return expr == "0 2 * * *"
}

type cfgLimits struct {
	svc      *services.ConfigService
	tags     *cfgTagRepo
	notifs   *cfgNotifRepo
	monitors *cfgMonRepo
	pages    *cfgPages
	windows  *cfgWindows
}

func newCfgLimits() *cfgLimits {
	c := &cfgLimits{
		tags: newCfgTagRepo(), notifs: newCfgNotifRepo(), monitors: newCfgMonRepo(),
		pages:   &cfgPages{rows: map[int64]*domain.StatusPage{}},
		windows: &cfgWindows{rows: map[int64]*domain.MaintenanceWindow{}},
	}
	c.svc = services.NewConfigService(memory.NewConfigKeyRepo(), c.tags, cfgNilProxy{}, c.notifs, cfgNilGroup{}, c.monitors,
		cfgNilMT{}, cfgNilMN{}, cfgNilGN{}, c.pages, cfgNilSPM{}, c.windows, cfgNilMM{}, cfgPass{})
	// By name, so that this file also builds where the service has no such
	// method and the test can report what is accepted.
	if m := reflect.ValueOf(c.svc).MethodByName("SetCronEvaluator"); m.IsValid() {
		m.Call([]reflect.Value{reflect.ValueOf(&cfgCron{})})
	}
	return c
}

func cfgDoc(spec services.ConfigSpec) *services.ConfigDocument {
	return &services.ConfigDocument{APIVersion: services.ConfigAPIVersion, Kind: services.ConfigKind, Spec: spec}
}

func (c *cfgLimits) apply(t *testing.T, doc *services.ConfigDocument) *services.ConfigApplyResult {
	t.Helper()
	res, err := c.svc.Apply(context.Background(), 1, doc, services.ConfigApplyOptions{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	return res
}

func TestConfigRecreatesItemsDeletedElsewhere(t *testing.T) {
	ctx := context.Background()
	c := newCfgLimits()
	doc := cfgDoc(services.ConfigSpec{
		Tags:          []services.ConfigTag{{Key: "prod", Name: "prod"}},
		Notifications: []services.ConfigNotification{{Key: "ops", Name: "Ops", Type: "webhook"}},
		Monitors:      []services.ConfigMonitor{{Key: "api", Name: "API", Type: "http"}, {Key: "db", Name: "DB", Type: "http"}},
		StatusPages:   []services.ConfigStatusPage{{Key: "public", Slug: "public", Title: "Public"}},
		MaintenanceWindows: []services.ConfigMaintenance{
			{Key: "nightly", Title: "Nightly", Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60},
		},
	})
	if res := c.apply(t, doc); res.Creates != 6 {
		t.Fatalf("first apply: %+v", res)
	}
	// What the web pages do: the stored key keeps pointing to the old ID.
	_ = c.tags.Delete(ctx, 1)
	_ = c.notifs.Delete(ctx, 1)
	_ = c.monitors.Delete(ctx, 1)
	delete(c.pages.rows, 1)
	delete(c.windows.rows, 1)

	plan, err := c.svc.Plan(ctx, 1, doc, services.ConfigApplyOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.Creates != 5 || plan.Updates != 0 || plan.Unchanged != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if res := c.apply(t, doc); res.Creates != 5 {
		t.Fatalf("second apply: %+v", res)
	}
	if res := c.apply(t, doc); res.Creates+res.Updates != 0 || res.Unchanged != 6 {
		t.Fatalf("third apply: %+v", res)
	}
}

func TestConfigRefusesMaintenanceThatNeverApplies(t *testing.T) {
	const start, end = "2027-01-01T00:00:00Z", "2027-01-01T02:00:00Z"
	for name, mw := range map[string]services.ConfigMaintenance{
		"unknown zone":      {Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60, Timezone: "Asia/Bangkk"},
		"unknown strategy":  {Strategy: "recurring"},
		"no duration":       {Strategy: "cron", CronExpr: "0 2 * * *"},
		"no dates":          {Strategy: "single"},
		"ends before start": {Strategy: "single", StartDate: end, EndDate: start},
		"unreadable date":   {Strategy: "single", StartDate: "tomorrow", EndDate: end},
		"never starts":      {Strategy: "cron", CronExpr: "0 2 31 2 *", Duration: 60},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCfgLimits()
			mw.Key, mw.Title = "w", "W"
			doc := cfgDoc(services.ConfigSpec{MaintenanceWindows: []services.ConfigMaintenance{mw}})
			errs := c.svc.Validate(context.Background(), doc)
			if len(errs) != 1 || !strings.HasPrefix(errs[0], "maintenance_window w: ") || strings.Contains(errs[0], "validation error") {
				t.Errorf("errors = %q", errs)
			}
			if _, err := c.svc.Apply(context.Background(), 1, doc, services.ConfigApplyOptions{}); err == nil || len(c.windows.rows) != 0 {
				t.Errorf("apply error = %v, %d windows stored", err, len(c.windows.rows))
			}
		})
	}
	c := newCfgLimits()
	good := cfgDoc(services.ConfigSpec{MaintenanceWindows: []services.ConfigMaintenance{
		{Key: "a", Title: "A", Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60},
		{Key: "b", Title: "B", Strategy: "single", StartDate: "2027-01-01T07:00:00+07:00", EndDate: end},
	}})
	c.apply(t, good)
	if res := c.apply(t, good); res.Unchanged != 2 || res.Updates != 0 {
		t.Fatalf("second apply: %+v", res)
	}
	if got := c.windows.rows[2].StartDate; got.Location() != time.UTC || got.Hour() != 0 {
		t.Fatalf("start = %v", got)
	}
}

func TestConfigAppliesSaveLimits(t *testing.T) {
	long := strings.Repeat("ก", 256)
	for want, spec := range map[string]services.ConfigSpec{
		"monitor m: name must be at most 255 characters":      {Monitors: []services.ConfigMonitor{{Key: "m", Name: long, Type: "http"}}},
		"monitor m: max_retries must be between 0 and":        {Monitors: []services.ConfigMonitor{{Key: "m", Name: "M", Type: "http", MaxRetries: -1}}},
		"monitor m: config must be at most 64 KiB":            {Monitors: []services.ConfigMonitor{{Key: "m", Name: "M", Type: "http", Config: map[string]any{"body": strings.Repeat("x", 70<<10)}}}},
		"notification n: name must be at most 255 characters": {Notifications: []services.ConfigNotification{{Key: "n", Name: long, Type: "webhook"}}},
		"proxy p: host must be a name or address":             {Proxies: []services.ConfigProxy{{Key: "p", Protocol: "http", Host: "http://proxy.local", Port: 3128}}},
		"status_page s: favicon must be":                      {StatusPages: []services.ConfigStatusPage{{Key: "s", Slug: "s", Title: "S", Favicon: "javascript:x"}}},
	} {
		errs := newCfgLimits().svc.Validate(context.Background(), cfgDoc(spec))
		if len(errs) != 1 || !strings.HasPrefix(errs[0], want) {
			t.Errorf("errors = %.200q, want %q", errs, want)
		}
	}
}

func TestConfigStatusPageSettlesAfterOneApply(t *testing.T) {
	zero := 0.0
	c := newCfgLimits()
	doc := cfgDoc(services.ConfigSpec{StatusPages: []services.ConfigStatusPage{
		{Key: "plain", Slug: "plain", Title: "Plain"},
		{Key: "locked", Slug: "locked", Title: "Locked", Theme: "dark", AccessCode: "open sesame", SLATarget: &zero},
	}})
	c.apply(t, doc)
	// Items of one kind are created in the order of their keys.
	hash := c.pages.rows[1].PasswordHash
	if res := c.apply(t, doc); res.Unchanged != 2 || res.Plan.Updates != 0 || c.pages.updates != 0 {
		t.Fatalf("second apply: %+v, %d updates", res.Plan, c.pages.updates)
	}
	doc.Spec.StatusPages[1].AccessCode = "another code"
	if res := c.apply(t, doc); res.Updates != 1 || c.pages.rows[1].PasswordHash == hash {
		t.Fatalf("a new code was not stored: %+v", res.Plan)
	}
}

func TestConfigStatusPageBranding(t *testing.T) {
	ctx := context.Background()
	shown, hidden := true, false
	c := newCfgLimits()
	page := services.ConfigStatusPage{Key: "p", Slug: "p", Title: "P", ShowPoweredBy: &hidden, Favicon: "https://example.test/a.ico"}
	c.apply(t, cfgDoc(services.ConfigSpec{StatusPages: []services.ConfigStatusPage{page, {Key: "q", Slug: "q", Title: "Q"}}}))
	if got := c.pages.rows[1]; got.ShowPoweredBy || got.Favicon != page.Favicon {
		t.Fatalf("created page = %+v", got)
	}
	if !c.pages.rows[2].ShowPoweredBy {
		t.Fatal("a new page that leaves show_powered_by out hides the line")
	}
	out, err := c.svc.Export(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range out.Spec.StatusPages {
		if got.Key == "p" && (got.ShowPoweredBy == nil || *got.ShowPoweredBy || got.Favicon != page.Favicon) {
			t.Fatalf("exported page = %+v", got)
		}
	}
	page.ShowPoweredBy, page.Favicon = &shown, "/b.ico"
	if res := c.apply(t, cfgDoc(services.ConfigSpec{StatusPages: []services.ConfigStatusPage{page}})); res.Updates != 1 {
		t.Fatalf("update: %+v", res.Plan)
	}
	if got := c.pages.rows[1]; !got.ShowPoweredBy || got.Favicon != "/b.ico" {
		t.Fatalf("updated page = %+v", got)
	}
	// Leaving both out keeps what the page has.
	page.ShowPoweredBy, page.Favicon = nil, ""
	if res := c.apply(t, cfgDoc(services.ConfigSpec{StatusPages: []services.ConfigStatusPage{page}})); res.Updates != 0 {
		t.Fatalf("omitted fields changed the page: %+v", res.Plan)
	}
}
