package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/probe"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// T28: count HTTP checks independently of the edge database. An old and a new
// hub owner both offer the same assignment while its first check is in flight.
func TestProbeTakeoverRunsInFlightCheckOnce(t *testing.T) {
	dir, connection, token := startTakeoverProbe(t)
	hub, err := sqlite.NewDB(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	if err := repository.RunMigrations(hub.DB, "sqlite"); err != nil {
		t.Fatal(err)
	}
	// On a slow disk, the migrations take more than half a minute. The limit is for the rest.
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()

	var requests atomic.Int64
	firstRequest := make(chan struct{})
	releaseRequest := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseRequest) })
	var watchControl atomic.Bool
	var controlRequests atomic.Int64
	controlChecked := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/held":
			if requests.Add(1) == 1 {
				close(firstRequest)
			}
			select {
			case <-releaseRequest:
			case <-r.Context().Done():
				return
			}
		case "/control":
			if watchControl.Load() && controlRequests.Add(1) == 2 {
				close(controlChecked)
			}
		default:
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	defer release()

	registration := domain.Probe{ID: connection.ProbeID, Kind: domain.ProbeKindRemote, Key: "counted", Name: "Counted checker", Enabled: true}
	if err := repository.NewProbeRegistryStore(hub).Create(ctx, &registration); err != nil {
		t.Fatal(err)
	}
	owners := repository.NewProbeConnectorStore(hub)
	document := takeoverCheckConfig(t, connection, target.URL)
	startOwner := func(runtime domain.ProbeRuntimeLease) (domain.ProbeConnectorLease, <-chan error) {
		t.Helper()
		lease, err := owners.AcquireRuntimeConnector(ctx, runtime)
		if err != nil {
			t.Fatal(err)
		}
		transport := probe.NewHubTransport(probe.EndpointPolicy{AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}})
		input := domain.ProbeSessionInput{Connection: connection, Token: token, OwnerID: lease.OwnerID, Generation: lease.Generation, ConfigDocument: document}
		contact := func(ctx context.Context, report domain.ProbeQueueReport) error {
			return owners.RecordConnectorContact(ctx, lease, report)
		}
		applied := make(chan domain.ProbeActiveConfig, 1)
		stopped := make(chan error, 1)
		// An unavailable ingest sink keeps the original observations in the edge
		// outbox for inspection. The TLS session still establishes and syncs config.
		sessionCtx, stop := context.WithCancel(ctx)
		joined := make(chan struct{})
		t.Cleanup(func() { stop(); <-joined })
		go func() {
			defer close(joined)
			stopped <- transport.Run(sessionCtx, input, contact, func(ctx context.Context, receipt domain.ProbeActiveConfig) error {
				select {
				case applied <- receipt:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}, nil)
		}()
		select {
		case receipt := <-applied:
			if receipt.Revision != 12 || receipt.AssignmentCount != 2 || receipt.ProbeID != connection.ProbeID {
				t.Fatalf("unexpected applied configuration: %+v", receipt)
			}
		case err := <-stopped:
			t.Fatalf("owner %s exited before config receipt: %v", runtime.OwnerID, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return lease, stopped
	}

	first, err := owners.AcquireRuntime(ctx, connection.ProbeID, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	firstLease, firstDone := startOwner(first)
	select {
	case <-firstRequest:
	case err := <-firstDone:
		t.Fatalf("first owner exited before checker ran: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	secondID := uuid.NewString()
	if _, err := owners.AcquireRuntime(ctx, connection.ProbeID, secondID); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("unexpired owner lost its lease: %v", err)
	}
	// Advance only the old owner's stored deadline. Leave its client connected
	// until the replacement authenticates with the newly allocated generation.
	if _, err := hub.ExecContext(ctx, "UPDATE probe_runtime_owners SET lease_until=0 WHERE probe_id=? AND owner_id=? AND epoch=?", first.ProbeID, first.OwnerID, first.Epoch); err != nil {
		t.Fatal(err)
	}
	second, err := owners.AcquireRuntime(ctx, connection.ProbeID, secondID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-firstDone:
		t.Fatalf("old session exited before replacement connected: %v", err)
	default:
	}
	secondLease, secondDone := startOwner(second)
	if second.Epoch <= first.Epoch || secondLease.Generation <= firstLease.Generation {
		t.Fatalf("takeover did not advance authority: %+v / %+v", firstLease, secondLease)
	}
	select {
	case _ = <-firstDone:
	case <-ctx.Done():
		t.Fatal("replaced TLS session stayed open")
	}
	if err := owners.SetConnectorConnected(ctx, firstLease, false); !errors.Is(err, ports.ErrConflict) {
		t.Fatalf("old owner's disconnect accepted after takeover: %v", err)
	}
	// The first control call may already have been in transit. Its successor
	// starts after an entire scheduling interval under the replacement.
	watchControl.Store(true)
	select {
	case <-controlChecked:
	case err := <-secondDone:
		t.Fatalf("replacement exited before control check: %v", err)
	case <-ctx.Done():
		t.Fatal("independent control checker did not run under the new owner")
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("target received %d checks while the original request was in flight", n)
	}
	release()

	edgeDB, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "edge.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = edgeDB.Close() }()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var rows int
		var status string
		if err := edgeDB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(json_extract(CAST(payload AS TEXT), '$.data.status')), '')
			FROM edge_telemetry_outbox WHERE kind='observation'
			AND json_extract(CAST(payload AS TEXT), '$.data.monitor_id')=42`).Scan(&rows, &status); err != nil {
			t.Fatal(err)
		}
		if rows > 0 {
			if n := requests.Load(); rows != 1 || n != 1 || status != "UP" {
				t.Fatalf("held monitor produced %d target calls, %d durable observations, status %q", n, rows, status)
			}
			var generation, revision int64
			var stream string
			if err := edgeDB.QueryRowContext(ctx, "SELECT connection_generation, config_revision, stream_id FROM edge_identity WHERE id=1").Scan(&generation, &revision, &stream); err != nil {
				t.Fatal(err)
			}
			if generation != secondLease.Generation || revision != 12 || stream != connection.StreamID {
				t.Fatalf("edge ended at generation %d, revision %d, stream %q", generation, revision, stream)
			}
			select {
			case err := <-secondDone:
				t.Fatalf("replacement closed during the counted check: %v", err)
			default:
			}
			return
		}
		select {
		case <-ticker.C:
		case err := <-secondDone:
			t.Fatalf("replacement exited before durable observation: %v", err)
		case <-ctx.Done():
			t.Fatal("original request did not commit its UP observation")
		}
	}
}

func takeoverCheckConfig(t *testing.T, connection domain.ProbeCredentialMetadata, target string) []byte {
	t.Helper()
	data, err := os.ReadFile("../../internal/adapters/probe/testdata/v1/valid/config-snapshot-http.json")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := probe.DecodeConfigSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.HubID, snapshot.ProbeID = connection.HubID, connection.ProbeID
	snapshot.NotificationChannels = snapshot.NotificationChannels[:0]
	snapshot.NotificationTemplates = snapshot.NotificationTemplates[:0]
	snapshot.MaintenanceWindows = snapshot.MaintenanceWindows[:0]
	snapshot.ProxyBindings = snapshot.ProxyBindings[:0]
	snapshot.EscalationPolicies = snapshot.EscalationPolicies[:0]
	snapshot.Watchdog.Enabled = false
	snapshot.Watchdog.NotificationIDs = []int64{}
	held := snapshot.Assignments[0]
	held.RequiredCapabilities = []string{"checker.http.v1"}
	held.NotificationIDs, held.MaintenanceIDs = []int64{}, []int64{}
	held.NotificationLinks = []probe.ConfigNotificationLink{}
	held.ProxyBindingKey, held.EscalationPolicyID = nil, nil
	held.Monitor.Interval, held.Monitor.Timeout = 3600, 60
	held.Monitor.CertExpiryNotify = false
	held.Monitor.Config = json.RawMessage(`{"url":"` + target + `/held"}`)
	control := held
	control.MonitorID, control.Monitor.Interval = 43, 1
	control.Monitor.Config = json.RawMessage(`{"url":"` + target + `/control"}`)
	snapshot.Assignments = []probe.ConfigAssignment{held, control}
	document, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return document
}
