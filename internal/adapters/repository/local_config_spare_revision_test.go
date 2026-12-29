package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// flakyActivation fails chosen calls once, as a busy database does. While an
// apply is failing, meanwhile lets another hub get ahead.
type flakyActivation struct {
	ports.ProbeConfigActivationRepository
	failActivate, failRead int
	meanwhile              func()
}

var errBusyDatabase = errors.New("lock wait timeout")

func (r *flakyActivation) ActivateLocal(ctx context.Context, p ports.LocalActivationParams) (*domain.ProbeActiveConfig, error) {
	if r.failActivate > 0 {
		r.failActivate--
		if r.meanwhile != nil {
			r.meanwhile()
		}
		return nil, errBusyDatabase
	}
	return r.ProbeConfigActivationRepository.ActivateLocal(ctx, p)
}

func (r *flakyActivation) ReadAppliedLocal(ctx context.Context) (*domain.LocalProbeConfigDefinition, error) {
	if r.failRead > 0 {
		r.failRead--
		return nil, errBusyDatabase
	}
	return r.ProbeConfigActivationRepository.(ports.LocalAppliedConfigReader).ReadAppliedLocal(ctx)
}

// TestLocalRefreshAppliesSpareRevision covers several hub processes on one
// database. One of them publishes a copy it then cannot apply, while the applied
// settings are already current. The region must not read as pending from then on.
func TestLocalRefreshAppliesSpareRevision(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			for name, run := range map[string]func(*testing.T, probeRegistryFixture, *spareHubs){
				"AnotherHubAppliesFirst": testSpareAnotherHubAppliesFirst,
				"ReadAndApplyFail":       testSpareReadAndApplyFail,
				"SpareIsOutdated":        testSpareIsOutdated,
			} {
				t.Run(name, func(t *testing.T) {
					f := newProbeRegistryFixture(t, engine)
					run(t, f, newSpareHubs(t, f))
				})
			}
		})
	}
}

type spareHubs struct {
	monitor        int64
	a, b           *services.LocalProbeConfigRefreshService
	flakyA, flakyB *flakyActivation
}

func newSpareHubs(t *testing.T, f probeRegistryFixture) *spareHubs {
	t.Helper()
	h := &spareHubs{monitor: seedLocalDelivery(t, f)}
	hub := func() (*services.LocalProbeConfigRefreshService, *flakyActivation) {
		db := reopenConfigDB(t, f)
		prepared := protectedConfigService(t, configRepo(f, db))
		flaky := &flakyActivation{ProbeConfigActivationRepository: activationRepo(f, db)}
		validation := services.NewLocalProbeConfigValidationService(prepared, probe.NewLocalConfigValidator(checker.Get, notifier.Get))
		return services.NewLocalProbeConfigRefreshService(repository.NewLocalProbeConfigSourceStore(db), probe.LocalConfigEncoder{}, prepared,
			services.NewLocalProbeConfigActivationService(validation, flaky), flaky, installationRepo(f, db)), flaky
	}
	h.a, h.flakyA = hub()
	h.b, h.flakyB = hub()
	h.refresh(t, h.a)
	return h
}

func (h *spareHubs) refresh(t *testing.T, hub *services.LocalProbeConfigRefreshService) {
	t.Helper()
	if _, err := hub.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (h *spareHubs) rename(t *testing.T, f probeRegistryFixture, name string) {
	t.Helper()
	if _, err := f.db.ExecContext(t.Context(), "UPDATE monitors SET name = ? WHERE id = ?", name, h.monitor); err != nil {
		t.Fatal(err)
	}
}

func spareRevisions(t *testing.T, f probeRegistryFixture) services.ProbeDiagnosticSummary {
	t.Helper()
	facts, err := repository.NewProbeDiagnosticsStore(f.db).GetProbeDiagnostics(t.Context(), domain.LocalProbeID)
	if err != nil {
		t.Fatal(err)
	}
	return services.ProbeDiagnosticsSummary(time.Now(), *facts)
}

// settle runs the periodic refresh of both hubs and expects one stable revision.
func (h *spareHubs) settle(t *testing.T, f probeRegistryFixture) {
	t.Helper()
	before := spareRevisions(t, f)
	if before.DesiredConfigRevision <= before.AppliedConfigRevision {
		t.Fatalf("fixture left no spare copy: published %d, applied %d", before.DesiredConfigRevision, before.AppliedConfigRevision)
	}
	h.refresh(t, h.b)
	settled := spareRevisions(t, f)
	if settled.ConfigSyncStatus != services.ProbeConfigSyncApplied || settled.DesiredConfigRevision != settled.AppliedConfigRevision {
		t.Fatalf("still %q: published %d, applied %d", settled.ConfigSyncStatus, settled.DesiredConfigRevision, settled.AppliedConfigRevision)
	}
	for range 3 {
		h.refresh(t, h.a)
		h.refresh(t, h.b)
	}
	if again := spareRevisions(t, f); again.DesiredConfigRevision != settled.DesiredConfigRevision || again.AppliedConfigRevision != settled.AppliedConfigRevision {
		t.Fatalf("quiet refreshes moved revision %d to %d", settled.AppliedConfigRevision, again.AppliedConfigRevision)
	}
	applied, err := h.flakyA.ReadAppliedLocal(t.Context())
	if err != nil || applied == nil || applied.Revision != settled.AppliedConfigRevision {
		t.Fatal("the applied revision does not hold the current settings", err)
	}
}

func testSpareAnotherHubAppliesFirst(t *testing.T, f probeRegistryFixture, h *spareHubs) {
	h.rename(t, f, "changed")
	h.flakyA.failActivate = 1 // Hub A publishes the change, but has yet to apply it.
	if _, err := h.a.Refresh(t.Context()); !errors.Is(err, errBusyDatabase) {
		t.Fatal(err)
	}
	h.flakyB.failActivate = 1 // Hub B cannot apply that copy, and publishes its own too late.
	h.flakyB.meanwhile = func() { h.refresh(t, h.a) }
	if _, err := h.b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The same call may already repair it. Otherwise the next refresh does.
	if s := spareRevisions(t, f); s.DesiredConfigRevision > s.AppliedConfigRevision {
		h.settle(t, f)
	} else if s.ConfigSyncStatus != services.ProbeConfigSyncApplied {
		t.Fatalf("shown as %q", s.ConfigSyncStatus)
	}
}

func testSpareReadAndApplyFail(t *testing.T, f probeRegistryFixture, h *spareHubs) {
	h.flakyB.failRead, h.flakyB.failActivate = 1, 1
	if _, err := h.b.Refresh(t.Context()); !errors.Is(err, errBusyDatabase) {
		t.Fatal(err)
	}
	// Another failure must not add more copies while the applied one is current.
	h.flakyB.failActivate = 1
	before := spareRevisions(t, f)
	h.refresh(t, h.b)
	if after := spareRevisions(t, f); after.DesiredConfigRevision != before.DesiredConfigRevision {
		t.Fatalf("published revision went from %d to %d", before.DesiredConfigRevision, after.DesiredConfigRevision)
	}
	h.settle(t, f)
}

func testSpareIsOutdated(t *testing.T, f probeRegistryFixture, h *spareHubs) {
	var name string
	if err := f.db.QueryRowContext(t.Context(), "SELECT name FROM monitors WHERE id = ?", h.monitor).Scan(&name); err != nil {
		t.Fatal(err)
	}
	h.rename(t, f, "short-lived")
	h.flakyB.failActivate = 1
	if _, err := h.b.Refresh(t.Context()); !errors.Is(err, errBusyDatabase) {
		t.Fatal(err)
	}
	applied, err := h.flakyA.ReadAppliedLocal(t.Context())
	if applied != nil || !errors.Is(err, ports.ErrConflict) {
		t.Fatal("the change did not make the applied settings outdated", err)
	}
	h.rename(t, f, name) // The user undoes the change, so the applied copy is current again.
	h.settle(t, f)
}
