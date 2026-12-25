package probe

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/checker"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/notifier"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/edge"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// A database that is DOWN or in maintenance is not measured, but its last
// capacity sample is still current. The probe must be able to describe both in
// one snapshot: an error here closes its hub session again and again until the
// database is measured again.
func TestCurrentSnapshotWithoutNewCapacitySamples(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Microsecond)
	config := m2Config(t)
	start, end := Timestamp(at.Add(4*time.Second)), Timestamp(at.Add(6*time.Second))
	window := &config.MaintenanceWindows[0]
	window.Active, window.Strategy, window.StartDate, window.EndDate, window.CronExpr, window.Duration = true, "single", &start, &end, "", 0
	first := &config.Assignments[0]
	first.RequiredCapabilities, first.ProxyBindingKey = []string{"checker.database.v1"}, nil
	first.Monitor.Type, first.Monitor.AcceptedStatusCodes, first.Monitor.MaxRetries = "database", []string{}, 0
	first.Monitor.Config = json.RawMessage(`{"engine":"redis","connection_string":"redis://db.example.test/0","check_session_pool":true,"check_storage":true}`)

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	identity := domain.EdgeIdentity{ProbeID: config.ProbeID, StreamID: uuid.NewString(), Fingerprint: strings.Repeat("a", 64)}
	store, err := edge.Open(t.Context(), dir, identity, edge.WithTelemetryEncoder(EdgeTelemetryEncoder{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	hash := sha256.Sum256([]byte("snapshot-test"))
	if err := store.IssueEnrollmentToken(t.Context(), domain.EdgeEnrollmentToken{Hash: hash, IssuedAt: at, ExpiresAt: at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitEnrollment(t.Context(), hash, domain.EdgeEnrollment{HubID: config.HubID, ProbeID: config.ProbeID, EnrollmentID: uuid.NewString(), CredentialVersion: 1, TokenHash: hash, AppliedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptConnectionGeneration(t.Context(), config.HubID, 1); err != nil {
		t.Fatal(err)
	}
	protector, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{0x73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := services.NewEdgeConfigService(store, store, NewEdgeConfigDecoder(checker.Get, notifier.Get), protector).Apply(t.Context(), configBytes(t, config), 1, at)
	if err != nil {
		t.Fatal(err)
	}

	recorder, checks := services.NewEdgeRecordingService(store, store, nil), 0
	describe := func(result ports.CheckResult) MonitorState {
		t.Helper()
		if _, err := recorder.Record(t.Context(), resolved, resolved.Assignments[0], result, at.Add(time.Duration(checks)*time.Second)); err != nil {
			t.Fatal(err)
		}
		checks++
		source, err := store.ReadCurrentSnapshot(t.Context(), domain.EdgeReplayFence{HubID: config.HubID, ProbeID: config.ProbeID, StreamID: identity.StreamID, ConnectionGeneration: 1}, at)
		if err != nil {
			t.Fatal(err)
		}
		_, document, err := encodeCurrentSnapshot(source)
		if err != nil {
			t.Fatalf("snapshot after check %d: %v", checks, err)
		}
		snapshot, err := DecodeStateSnapshot(document)
		if err != nil || len(snapshot.States) != 1 {
			t.Fatalf("hub cannot read the snapshot after check %d: %+v %v", checks, snapshot, err)
		}
		return snapshot.States[0]
	}
	measured := func(percent float64) ports.CheckResult {
		result := ports.CheckResult{Status: domain.StatusUp}
		for _, kind := range []string{domain.MonitorConditionSessionPool, domain.MonitorConditionStorage} {
			sample := wireTestCondition(domain.ConditionStateOK, percent, time.Time{})
			sample.Kind, sample.StaleAfter = kind, time.Time{}
			result.Conditions = append(result.Conditions, sample)
		}
		return result
	}

	for _, tc := range []struct {
		result  ports.CheckResult
		status  string
		sampled int // the check whose measurements the snapshot carries
		percent float64
	}{
		{measured(10), "UP", 0, 10},
		{ports.CheckResult{Status: domain.StatusDown}, "DOWN", 0, 10},
		{ports.CheckResult{Status: domain.StatusDown}, "DOWN", 0, 10},
		{measured(20), "UP", 3, 20},
		{ports.CheckResult{Status: domain.StatusUp}, "MAINTENANCE", 3, 20},
		{ports.CheckResult{Status: domain.StatusUp}, "MAINTENANCE", 3, 20},
		{measured(30), "UP", 6, 30},
	} {
		state := describe(tc.result)
		if state.Status != tc.status || len(state.Conditions) != 2 {
			t.Fatalf("check %d: %+v", checks, state)
		}
		for _, condition := range state.Conditions {
			if want := at.Add(time.Duration(tc.sampled) * time.Second); condition.EffectiveState == nil || *condition.EffectiveState != "ok" || condition.Percent == nil || *condition.Percent != tc.percent || !time.Time(condition.ObservedAt).Equal(want) {
				t.Fatalf("check %d: %s sample is not the one from check %d: %+v", checks, condition.Kind, tc.sampled+1, condition)
			}
		}
	}
}
