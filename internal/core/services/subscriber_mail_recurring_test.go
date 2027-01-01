package services

import (
	"strings"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
)

type fixedNextStart time.Time

func (f fixedNextStart) NextStart(_ string, _ time.Time, loc *time.Location) (time.Time, bool) {
	return time.Time(f).In(loc), true
}

func TestMaintenanceMailNamesTheNextStart(t *testing.T) {
	mailer := &hookMailer{}
	svc, _ := subscribedPage(t, mailer, 1)
	svc.SetSchedules(fixedNextStart(time.Date(2027, 1, 12, 18, 30, 0, 0, time.UTC)))
	window := &domain.MaintenanceWindow{Title: "Update", Strategy: "cron", CronExpr: "30 1 * * 3", Duration: 45, Timezone: "Asia/Bangkok"}
	if err := svc.NotifyMaintenanceScheduled(t.Context(), window, []int64{1}); err != nil {
		t.Fatal(err)
	}
	waitForMail(svc)
	for _, want := range []string{
		"Next start: Wed, 13 Jan 2027 01:30 (Asia/Bangkok, UTC+07:00)",
		"Repeats: 30 1 * * 3 (cron, Asia/Bangkok)",
		"Duration: 45 minutes",
	} {
		if mail := mailer.last(); !strings.Contains(mail.Text, want+"\n") || !strings.Contains(mail.HTML, want) {
			t.Errorf("mail misses %q:\n%s\n%s", want, mail.Text, mail.HTML)
		}
	}
}
