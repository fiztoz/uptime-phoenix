package services

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

func TestResolveReplacesValuesARegionCannotApply(t *testing.T) {
	source := localConfigSourceFixture()
	m := source.Assignments[1].Monitor
	m.Name, m.Description, m.Owner = strings.Repeat("ก", 300), strings.Repeat("ก", 6000), "ops"
	m.Interval, m.Timeout = -1, math.NaN()
	m.RetryInterval, m.MaxRetries, m.ResendInterval = -5, -1, math.MaxInt
	m.AcceptedStatusCodes = []string{"200-299", "", "301", "200-299"}
	source.Assignments[0].Monitor.Name = " \t"
	source.Assignments[1].Tags = []domain.ProbeConfigTag{{Name: "b", Value: "2"}, {Name: " "}, {Name: "a", Value: "1"}, {Name: "b", Value: "1"}}
	source.Notifications[101].Name, source.Notifications[101].Type = "", "webhook"
	source.Templates[30].Provider = "discord"
	source.Proxies[40].Host = "http://proxy.test"
	source.Policies[20].Steps = []domain.EscalationStep{{StepOrder: 1, NotificationIDs: nil}, {StepOrder: 2, NotificationIDs: []int64{102}}}
	before := *m

	out, err := ResolveLocalProbeConfig(source)
	if err != nil {
		t.Fatal(err)
	}
	got := out.Assignments[0].Monitor
	if utf8.RuneCountInString(got.Name) != 255 || len(got.Description) > 16<<10 || !utf8.ValidString(got.Description) || got.Owner != "ops" {
		t.Fatalf("texts: %d characters, %d bytes, owner %q", utf8.RuneCountInString(got.Name), len(got.Description), got.Owner)
	}
	if got.Interval != 60 || got.Timeout != 30 || got.RetryInterval != 0 || got.MaxRetries != 0 || got.ResendInterval != domain.MaxConfigMinutes {
		t.Fatalf("timing = %d/%v/%d/%d/%d", got.Interval, got.Timeout, got.RetryInterval, got.MaxRetries, got.ResendInterval)
	}
	if !reflect.DeepEqual(got.AcceptedStatusCodes, []string{"200-299", "301"}) {
		t.Fatalf("status codes = %v", got.AcceptedStatusCodes)
	}
	if want := []domain.ProbeConfigTag{{Name: "a", Value: "1"}, {Name: "b", Value: "1"}}; !reflect.DeepEqual(out.Assignments[0].Tags, want) {
		t.Fatalf("tags = %v", out.Assignments[0].Tags)
	}
	if name := out.Assignments[1].Monitor.Name; name != "Monitor 2" {
		t.Fatalf("blank name = %q", name)
	}
	if n := out.Notifications[0]; n.Name != "Channel 101" || n.TemplateID != nil || len(out.Templates) != 0 {
		t.Fatalf("channel = %+v with %d layouts", n, len(out.Templates))
	}
	if host := out.Proxies[0].Host; host != unusableProxyHost || !domain.ValidProxyHost(host) {
		t.Fatalf("proxy host = %q", host)
	}
	// Escalations under way name their next step by number.
	if steps := out.Policies[0].Steps; len(steps) != 2 || steps[1].StepOrder != 2 {
		t.Fatalf("local steps = %+v", steps)
	}

	// The source and its database rows stay as they were, and a second run
	// builds the same settings.
	if before.Name != m.Name || m.MaxRetries != -1 || source.Notifications[101].TemplateID == nil || source.Proxies[40].Host != "http://proxy.test" {
		t.Fatal("resolving changed the stored settings")
	}
	again, err := ResolveLocalProbeConfig(source)
	if err != nil || !reflect.DeepEqual(out, again) {
		t.Fatal("resolving the same settings twice gave different results", err)
	}
}

func TestResolveKeepsUsableSettings(t *testing.T) {
	source := localConfigSourceFixture()
	name := strings.Repeat("ก", 255)
	*source.Assignments[0].Monitor = domain.Monitor{ID: 2, Name: name, Interval: 30, Timeout: 1.25, RetryInterval: 10, MaxRetries: 3, ResendInterval: 5, AcceptedStatusCodes: []string{"301", "200-299"}}
	out, err := ResolveLocalProbeConfig(source)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*out.Assignments[1].Monitor, *source.Assignments[0].Monitor) {
		t.Fatalf("usable monitor changed: %+v", out.Assignments[1].Monitor)
	}
}

func TestResolveRemoteLeavesOutStepsWithoutChannels(t *testing.T) {
	source := localConfigSourceFixture()
	source.Probe.ID, source.Probe.Kind = "11111111-1111-4111-8111-111111111111", domain.ProbeKindRemote
	source.Assignments[0].Monitor.Name = strings.Repeat("ก", 200)
	ids := []int64{102}
	source.Policies[20].Steps = []domain.EscalationStep{
		{StepOrder: 1, WaitMinutes: 1}, {StepOrder: 2, WaitMinutes: 2, NotificationIDs: ids},
		{StepOrder: 3, WaitMinutes: 10}, {StepOrder: 4, WaitMinutes: 20}, {StepOrder: 5, WaitMinutes: 30, NotificationIDs: ids}, {StepOrder: 6, WaitMinutes: 5},
	}
	out, err := ResolveRemoteProbeConfig(source)
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.EscalationStep{{StepOrder: 1, WaitMinutes: 3, NotificationIDs: ids}, {StepOrder: 2, WaitMinutes: 60, NotificationIDs: ids}}
	if !reflect.DeepEqual(out.Policies[0].Steps, want) {
		t.Fatalf("steps = %+v, want %+v", out.Policies[0].Steps, want)
	}
	if name := out.Assignments[1].Monitor.Name; name != strings.Repeat("ก", 85) {
		t.Fatalf("name has %d bytes", len(name))
	}
	if len(source.Policies[20].Steps) != 6 {
		t.Fatal("resolving changed the stored policy")
	}
}

func TestConfigBuildErrorNamesTheSetting(t *testing.T) {
	cause := &domain.ConfigItemError{Kind: "monitor", ID: 12, Err: domain.ErrValidation}
	err := configBuildError(context.Background(), "validate local configuration", cause)
	if !errors.Is(err, domain.ErrValidation) || err.Error() != "validate local configuration: monitor 12: validation error" {
		t.Fatalf("error = %v", err)
	}
	leaky := &domain.ConfigItemError{Kind: "monitor", ID: 12, Err: errors.Join(domain.ErrValidation, errors.New("fixture-secret"))}
	if err := configBuildError(context.Background(), "validate local configuration", leaky); strings.Contains(err.Error(), "fixture-secret") {
		t.Fatal("error carries the cause")
	}
}

type scheduleChecker struct {
	fakeCronEval
	starts bool
}

func (c scheduleChecker) StartsEver(string, time.Time, *time.Location) bool { return c.starts }

func TestMaintenanceRefusesAScheduleThatNeverStarts(t *testing.T) {
	for _, starts := range []bool{false, true} {
		repo := &fakeMaintRepo{windows: map[int64]*domain.MaintenanceWindow{}}
		svc := NewMaintenanceService(repo, &fakeMaintLinkRepo{}, &scheduleChecker{starts: starts})
		err := svc.Create(t.Context(), &domain.MaintenanceWindow{Title: "w", Strategy: "cron", CronExpr: "every night", Duration: 60})
		if starts && err != nil || !starts && (!errors.Is(err, domain.ErrValidation) || len(repo.windows) != 0) {
			t.Fatalf("starts=%v: error %v, %d windows stored", starts, err, len(repo.windows))
		}
	}
	svc := NewMaintenanceService(&fakeMaintRepo{windows: map[int64]*domain.MaintenanceWindow{}}, &fakeMaintLinkRepo{}, &scheduleChecker{starts: true})
	if err := svc.Create(t.Context(), &domain.MaintenanceWindow{Title: "w", Strategy: "cron", CronExpr: "0 2 * * *", Duration: 60, Timezone: "Local"}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("host-local timezone: %v", err)
	}
}
