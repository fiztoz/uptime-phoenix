package repository_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestLocalDeliverySurvivesConfigChurn(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for _, scenario := range []string{"description", "other monitor", "before refresh", "recovery", "rotated", "rotated restored", "disabled restored", "unlinked", "paused", "corrupt origin", "corrupt then rotated"} {
				t.Run(scenario, func(t *testing.T) {
					p := newReviewPipeline(t, engine, true)
					p.useProductionAuthority(t)
					p.record(t, domain.StatusDown)
					if scenario == "recovery" {
						p.send(t)
						p.sender.alerts = nil
						p.record(t, domain.StatusUp)
					}
					claimed, err := p.outbox.ClaimDeliveries(t.Context(), domain.LocalProbeID, time.Now().UTC(), 5*time.Minute, 10)
					if err != nil || len(claimed) != 1 {
						t.Fatalf("claim count=%d err=%v", len(claimed), err)
					}
					item := claimed[0]
					refresh := func() int64 {
						t.Helper()
						active, err := refreshService(t, p.f, p.f.db).Refresh(t.Context())
						if err != nil || active.Revision <= 1 {
							t.Fatalf("refresh: active=%v err=%v", active, err)
						}
						return active.Revision
					}
					corrupt := func(revision int64) {
						t.Helper()
						if _, err := p.f.db.ExecContext(t.Context(), "UPDATE probe_config_snapshots SET protected_payload = ? WHERE probe_id = ? AND revision = ?", append([]byte{1}, bytes.Repeat([]byte{0}, 63)...), domain.LocalProbeID, revision); err != nil {
							t.Fatal(err)
						}
					}
					rotate := func() {
						t.Helper()
						if _, err := p.f.db.ExecContext(t.Context(), "UPDATE notifications SET config = ? WHERE id = ?", `{"url":"https://changed.example.test"}`, item.NotificationID); err != nil {
							t.Fatal(err)
						}
					}
					switch scenario {
					case "description", "before refresh", "recovery", "corrupt origin", "corrupt then rotated":
						p.monitor.Description = "description only"
						if err := p.repos.MonitorRepo.Update(t.Context(), p.monitor); err != nil {
							t.Fatal(err)
						}
					case "other monitor":
						localMonitor(t, p.f)
					case "rotated", "rotated restored":
						rotate()
					case "disabled restored":
						if _, err := p.f.db.ExecContext(t.Context(), "UPDATE notifications SET active = ? WHERE id = ?", false, item.NotificationID); err != nil {
							t.Fatal(err)
						}
					case "paused":
						p.monitor.Active = false
						if err := p.repos.MonitorRepo.Update(t.Context(), p.monitor); err != nil {
							t.Fatal(err)
						}
					case "unlinked":
						if err := p.repos.MonitorNotificationRepo.Detach(t.Context(), p.monitor.ID, item.NotificationID); err != nil {
							t.Fatal(err)
						}
					}
					if scenario == "before refresh" {
						if err := p.consumer.ProcessOne(t.Context(), item); !errors.Is(err, ports.ErrConflict) {
							t.Fatalf("source drift must remain retryable: %v", err)
						}
						stored, err := p.outbox.GetDeliveryIntent(t.Context(), domain.LocalProbeID, item.DeliveryID)
						if err != nil || stored.Status != domain.DeliveryStatusLeased || len(p.sender.alerts) != 0 {
							t.Fatal("source drift discarded work or sent before activation")
						}
					}
					revision := refresh()
					if scenario == "rotated restored" || scenario == "disabled restored" {
						if _, err := p.f.db.ExecContext(t.Context(), "UPDATE notifications SET config = ?, active = ? WHERE id = ?", `{"url":"https://example.com"}`, true, item.NotificationID); err != nil {
							t.Fatal(err)
						}
						refresh()
					}
					switch scenario {
					case "corrupt origin":
						corrupt(item.NotificationVersion)
					case "corrupt then rotated": // the channel has changed, whatever that revision said
						corrupt(revision)
						rotate()
						refresh()
					}
					processErr := p.consumer.ProcessOne(t.Context(), item)
					if (processErr != nil) != (scenario == "corrupt origin") {
						t.Fatalf("unexpected processing error: %v", processErr)
					}
					wantStatus, wantSends := domain.DeliveryStatusSuperseded, 0
					if scenario == "corrupt origin" {
						wantStatus = domain.DeliveryStatusLeased
					}
					if scenario == "description" || scenario == "other monitor" || scenario == "before refresh" || scenario == "recovery" {
						wantStatus, wantSends = domain.DeliveryStatusSent, 1
					}
					stored, err := p.outbox.GetDeliveryIntent(t.Context(), domain.LocalProbeID, item.DeliveryID)
					if err != nil || stored.Status != wantStatus || len(p.sender.alerts) != wantSends {
						t.Fatalf("outcome: err=%v status=%s sends=%d; want %s/%d", err, stored.Status, len(p.sender.alerts), wantStatus, wantSends)
					}
					if stored.NotificationVersion != item.NotificationVersion || stored.ConfigRevision != item.ConfigRevision {
						t.Fatal("delivery replay identity was rewritten")
					}
				})
			}
		})
	}
}

// countingProtector counts how often a stored revision is opened.
type countingProtector struct {
	ports.ProbeConfigProtector
	opened atomic.Int32
	takes  time.Duration
}

func (p *countingProtector) Open(ctx context.Context, metadata domain.ProbeConfigMetadata, ciphertext []byte) ([]byte, error) {
	p.opened.Add(1)
	time.Sleep(p.takes)
	return p.ProbeConfigProtector.Open(ctx, metadata, ciphertext)
}

// Right after a save, many results need the new revision at the same time.
func TestNewRevisionIsOpenedOnce(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			real, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{37}, 32))
			if err != nil {
				t.Fatal(err)
			}
			protector := &countingProtector{ProbeConfigProtector: real, takes: 200 * time.Millisecond}
			settings := repository.NewProbeActivationStore(p.f.db, probe.LocalConfigEncoder{}, protector)
			var reads atomic.Int32
			attachInPlaceQueryHook(p.f.db, &replayAssignmentLockHook{after: func(_ context.Context, e *bun.QueryEvent) {
				if strings.Contains(e.Query, "protected_payload") {
					reads.Add(1)
				}
			}})
			var results sync.WaitGroup
			for range 8 {
				results.Go(func() {
					if _, err := settings.ReadLocalCheck(t.Context(), p.monitor.ID, 1, 0); err != nil {
						t.Error(err)
					}
				})
			}
			results.Wait()
			if opened := protector.opened.Load(); opened != 1 {
				t.Fatalf("8 results opened the revision %d times", opened)
			}
			// The document can have several megabytes, so later results must not even read it.
			before := reads.Load()
			if _, err := settings.ReadLocalCheck(t.Context(), p.monitor.ID, 1, 0); err != nil || before == 0 || reads.Load() != before {
				t.Fatalf("the document was read %d times, then %d times: %v", before, reads.Load(), err)
			}
		})
	}
}

// Settings are saved several times while alerts wait. Both checks before a send compare
// all revisions since the outage began, and all settings are locked meanwhile. So each
// check may open a revision only once, not again for every alert.
func TestLocalDeliveryOpensAppliedRevisionsOnce(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			p := newReviewPipeline(t, engine, true)
			ctx := t.Context()
			real, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{37}, 32))
			if err != nil {
				t.Fatal(err)
			}
			protector := &countingProtector{ProbeConfigProtector: real}
			encoder := probe.LocalConfigEncoder{}
			activation := repository.NewProbeActivationStore(p.f.db, encoder, protector)
			p.consumer.SetActivationRepository(activation)
			authority := repository.NewOperativeDeliveryStore(p.f.db, probe.DeliveryCutoverCodec{}, real, nil, encoder, protector)
			p.consumer.SetProviderAuthority(authority, authority)
			user := p.f.user(t)
			for range 2 {
				if err := p.repos.MonitorNotificationRepo.Attach(ctx, p.monitor.ID, p.f.notification(t, user), true); err != nil {
					t.Fatal(err)
				}
			}
			origin, err := refreshService(t, p.f, p.f.db).Refresh(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.heartbeats.Record(ctx, p.monitor, ports.CheckResult{Status: domain.StatusDown, Message: "sample", AssignmentGeneration: 1, ConfigRevision: origin.Revision}); err != nil {
				t.Fatal(err)
			}
			current := origin
			for n := range 5 {
				p.monitor.Description = fmt.Sprint("save ", n)
				if err := p.repos.MonitorRepo.Update(ctx, p.monitor); err != nil {
					t.Fatal(err)
				}
				if current, err = refreshService(t, p.f, p.f.db).Refresh(ctx); err != nil {
					t.Fatal(err)
				}
			}
			p.send(t)
			if len(p.sender.alerts) != 3 || protector.opened.Load() != 2*6 {
				t.Fatalf("%d alerts sent, revisions opened %d times; want 3 alerts and 2 checks that open 6 revisions once", len(p.sender.alerts), protector.opened.Load())
			}
			// Rows that pass off the first revision as the current one are not trusted, although
			// the current one is known.
			links, err := p.repos.MonitorNotificationRepo.ListByMonitor(ctx, p.monitor.ID)
			if err != nil {
				t.Fatal(err)
			}
			if applied, err := activation.ReadAppliedLocalDelivery(ctx, links[0].NotificationID, origin.Revision); err != nil || applied == nil {
				t.Fatalf("the unchanged channel is refused: %v", err)
			}
			for _, table := range []string{"probe_config_applied_receipts", "probe_config_snapshots"} {
				if _, err := p.f.db.ExecContext(ctx, "UPDATE "+table+" SET sha256 = ? WHERE probe_id = ? AND revision = ?", current.SHA256, domain.LocalProbeID, origin.Revision); err != nil {
					t.Fatal(err)
				}
			}
			if applied, err := activation.ReadAppliedLocalDelivery(ctx, links[0].NotificationID, origin.Revision); err == nil || applied != nil {
				t.Fatal("a revision with the checksum of another one was accepted")
			}
		})
	}
}
