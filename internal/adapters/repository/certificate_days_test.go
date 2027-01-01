package repository_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

func TestCertificateDaysOfCurrentAssignments(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			f := newProbeRegistryFixture(t, engine)
			f.remote(t, probeRegistryID1, "remote")
			legacy, regional, without := f.monitor(t), f.monitor(t), f.monitor(t)
			if _, err := f.assignments.InitializeLocal(ctx, regional); err != nil {
				t.Fatal(err)
			}
			store := repository.NewCertificateDaysStore(f.db)
			save := func(monitorID int64, probe string, days int) {
				t.Helper()
				_, certs := boundAuxiliary(t, f, probe, 1)
				now := time.Now().UTC()
				if err := certs.Upsert(ctx, &ports.TLSInfo{MonitorID: monitorID, CheckedAt: now, NotAfter: now.AddDate(0, 0, days), DaysRemaining: days}); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(want map[int64]int) {
				t.Helper()
				got, err := store.CertificateDays(ctx, []int64{legacy, regional, without})
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("days = %v %v, want %v", got, err, want)
				}
			}
			expect(map[int64]int{})

			save(legacy, "local", 30)
			save(regional, "local", 20)
			save(regional, probeRegistryID1, 10) // Not assigned yet.
			expect(map[int64]int{legacy: 30, regional: 20})

			if _, err := f.assignments.Replace(ctx, regional, 1, []string{"local", probeRegistryID1}, domain.HealthPolicyAnyDown); err != nil {
				t.Fatal(err)
			}
			expect(map[int64]int{legacy: 30, regional: 10})

			if _, err := f.assignments.Replace(ctx, regional, 2, []string{"local"}, domain.HealthPolicyAnyDown); err != nil {
				t.Fatal(err)
			}
			expect(map[int64]int{legacy: 30, regional: 20})

			if got, err := store.CertificateDays(ctx, nil); err != nil || len(got) != 0 {
				t.Fatalf("no monitors: %v %v", got, err)
			}
		})
	}
}
