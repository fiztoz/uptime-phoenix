package repository_test

import (
	"strings"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// A check can report more text than an incident stores, such as a saved error page.
func TestOutageWithALongMessageIsStoredAndSent(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			result := ports.CheckResult{
				Status: domain.StatusDown, Message: "Unexpected status code 500\n\n" + strings.Repeat("หน้าแสดงข้อผิดพลาด ", 200),
				AssignmentGeneration: 1, ConfigRevision: 1,
			}
			if err := p.heartbeats.Record(t.Context(), p.monitor, result); err != nil {
				t.Fatalf("record the outage: %v", err)
			}
			p.send(t)
			if len(p.sender.alerts) != 1 {
				t.Fatalf("sent %d notifications, want 1", len(p.sender.alerts))
			}
			if got := p.sender.alerts[0].Message; !strings.HasPrefix(got, "Unexpected status code 500") {
				t.Errorf("message starts with %q", got[:min(len(got), 40)])
			}
		})
	}
}
