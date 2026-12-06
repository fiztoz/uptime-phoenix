package repository_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/auth"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/mariadb"
	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository/sqlite"
	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// probeRunningVersionRow is the durable evidence exactly as stored: all three
// columns together, or none of them.
type probeRunningVersionRow struct {
	version    sql.NullString
	stream     sql.NullString
	generation sql.NullInt64
	contact    sql.NullInt64
}

func (r probeRunningVersionRow) reported() bool {
	any := r.version.Valid || r.stream.Valid || r.generation.Valid
	if any != (r.version.Valid && r.stream.Valid && r.generation.Valid) {
		return false
	}
	return any
}

// TestProbeReportedRunningVersionContract pins running-version evidence on both
// engines. The evidence is the authenticated, validated hello's build text,
// stream identity and connector generation, paired with an accepted health
// contact: it is written in the same fenced statement as that contact, only for
// the exact live generation and only while the named stream is still the probe's
// active stream. Anything else stamps contact and leaves the evidence absent,
// and a newly acquired generation never inherits its predecessor's report.
func TestProbeReportedRunningVersionContract(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			f.remote(t, probeRegistryID1, "running-version")
			ctx := t.Context()
			store := repository.NewProbeConnectorStore(f.db)
			protector, err := auth.NewProbeConfigProtector(bytes.Repeat([]byte{9}, 32))
			if err != nil {
				t.Fatal(err)
			}
			installation, err := services.NewProbeInstallationService(installationRepo(f, f.db)).InitializeOrVerify(ctx, protector, "")
			if err != nil {
				t.Fatal(err)
			}
			meta := domain.ProbeCredentialMetadata{
				HubID: installation.HubID, ProbeID: probeRegistryID1, StreamID: probeRegistryID2,
				EnrollmentID: probeRegistryID3, CredentialVersion: 1,
				Endpoint: "wss://edge.example/ws/probe/v1", Fingerprint: strings.Repeat("a", 64),
			}
			cipher, err := protector.SealCredential(ctx, meta, "phx_probe_"+base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32)))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.PrepareConnection(ctx, domain.ProbeConnection{ProbeCredentialMetadata: meta, ProtectedCredential: cipher, State: "prepared", PreparedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err := store.ActivateConnection(ctx, meta.ProbeID, meta.EnrollmentID, meta.CredentialVersion, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}

			read := func(t *testing.T, db *bun.DB) probeRunningVersionRow {
				t.Helper()
				var row probeRunningVersionRow
				err := db.QueryRowContext(ctx, "SELECT reported_agent_version, reported_stream_id, reported_generation, last_contact_at FROM probe_sessions WHERE probe_id = ?", probeRegistryID1).
					Scan(&row.version, &row.stream, &row.generation, &row.contact)
				if err != nil {
					t.Fatal(err)
				}
				return row
			}
			// rewindContact keeps "contact never moves backward" from masking the
			// fact that the next frame is genuinely new evidence.
			rewindContact := func(t *testing.T) {
				t.Helper()
				if _, err := f.db.ExecContext(ctx, "UPDATE probe_sessions SET last_contact_at = ? WHERE probe_id = ?", time.Now().Add(-time.Minute).Unix(), probeRegistryID1); err != nil {
					t.Fatal(err)
				}
			}
			mustUnchanged := func(t *testing.T, name string, want probeRunningVersionRow) {
				t.Helper()
				got := read(t, f.db)
				if got.version != want.version || got.stream != want.stream || got.generation != want.generation {
					t.Fatalf("%s changed the evidence: %+v, want %+v", name, got, want)
				}
			}
			// mustAdvanceContact proves the frame was accepted as contact even
			// though no usable evidence came with it.
			mustAdvanceContact := func(t *testing.T, name string, before sql.NullInt64) {
				t.Helper()
				if after := read(t, f.db).contact; !after.Valid || before.Valid && after.Int64 <= before.Int64 {
					t.Fatalf("%s did not stamp contact: %v -> %v", name, before, after)
				}
			}

			first, err := store.AcquireConnector(ctx, probeRegistryID1, probeRegistryID2)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetConnectorConnected(ctx, first, true); err != nil {
				t.Fatal(err)
			}

			// Phase: connecting proves nothing about the peer's build.
			if got := read(t, f.db); got.reported() || got.contact.Valid {
				t.Fatalf("connect invented evidence: %+v", got)
			}

			// Phase: the validated hello's evidence is stored with the accepted
			// contact, for the exact leased generation.
			running := domain.ProbeRunningVersion{AgentVersion: "0.6.10", StreamID: meta.StreamID, Generation: first.Generation}
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: running}); err != nil {
				t.Fatal(err)
			}
			got := read(t, f.db)
			if !got.reported() || got.version.String != "0.6.10" || got.stream.String != meta.StreamID || got.generation.Int64 != first.Generation {
				t.Fatalf("validated evidence not stored: %+v", got)
			}
			if !got.contact.Valid {
				t.Fatalf("evidence stored without contact: %+v", got)
			}

			// Phase: a newer accepted frame refreshes evidence in the same
			// generation (a probe upgrade keeps its connector generation).
			rewindContact(t)
			running.AgentVersion = "0.6.11"
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: running}); err != nil {
				t.Fatal(err)
			}
			if got = read(t, f.db); got.version.String != "0.6.11" {
				t.Fatalf("evidence did not refresh: %+v", got)
			}
			want := got

			// Phase: a report naming another generation is not this session's
			// evidence, but it is still contact.
			rewindContact(t)
			other := running
			other.Generation = first.Generation + 1
			other.AgentVersion = "9.9.9"
			before := read(t, f.db).contact
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: other}); err != nil {
				t.Fatal(err)
			}
			mustAdvanceContact(t, "other generation", before)
			mustUnchanged(t, "other generation", want)

			// Phase: a report naming a stream that is not this probe's active
			// stream is not evidence about this connection.
			rewindContact(t)
			foreign := running
			foreign.StreamID = "44444444-4444-4444-8444-444444444444"
			foreign.AgentVersion = "9.9.9"
			before = read(t, f.db).contact
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: foreign}); err != nil {
				t.Fatal(err)
			}
			mustAdvanceContact(t, "inactive stream", before)
			mustUnchanged(t, "inactive stream", want)

			// Phase: unusable build text is not evidence and is never truncated.
			for _, unusable := range []struct {
				name    string
				version string
			}{
				{"over-long", strings.Repeat("a", domain.MaxReportedAgentVersionBytes+1)},
				{"blank", " "},
				{"non-printable", "0.6.11\x01"},
			} {
				rewindContact(t)
				report := running
				report.AgentVersion = unusable.version
				before = read(t, f.db).contact
				if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: report}); err != nil {
					t.Fatalf("%s: %v", unusable.name, err)
				}
				mustAdvanceContact(t, unusable.name, before)
				mustUnchanged(t, unusable.name, want)
			}

			// Phase: evidence follows the live active stream. A confirmed stream
			// reset rewrites probe_connections, so the retired stream's report is
			// refused and the replacement stream's report is accepted.
			rotated := "55555555-5555-4555-8555-555555555555"
			if _, err := f.db.ExecContext(ctx, "UPDATE probe_connections SET stream_id = ? WHERE probe_id = ?", rotated, probeRegistryID1); err != nil {
				t.Fatal(err)
			}
			rewindContact(t)
			retired := running
			retired.AgentVersion = "9.9.9"
			before = read(t, f.db).contact
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: retired}); err != nil {
				t.Fatal(err)
			}
			mustAdvanceContact(t, "retired stream", before)
			mustUnchanged(t, "retired stream", want)

			rewindContact(t)
			replacement := running
			replacement.StreamID = rotated
			replacement.AgentVersion = "0.7.0"
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: replacement}); err != nil {
				t.Fatal(err)
			}
			if got = read(t, f.db); got.version.String != "0.7.0" || got.stream.String != rotated || got.generation.Int64 != first.Generation {
				t.Fatalf("replacement stream evidence not stored: %+v", got)
			}
			want = got

			// Phase: contact never moves backward, so the evidence it carries
			// cannot either — even when the frame states a newer build.
			if _, err := f.db.ExecContext(ctx, "UPDATE probe_sessions SET last_contact_at = ? WHERE probe_id = ?", time.Now().Add(time.Hour).Unix(), probeRegistryID1); err != nil {
				t.Fatal(err)
			}
			skewed := replacement
			skewed.AgentVersion = "9.9.9"
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: skewed}); err != nil {
				t.Fatal(err)
			}
			mustUnchanged(t, "skewed retry", want)

			// Phase: fencing. A foreign owner, an older generation and an
			// expired lease are refused and change nothing.
			for name, lease := range map[string]domain.ProbeConnectorLease{
				"foreign owner":    {ProbeID: probeRegistryID1, OwnerID: probeRegistryID3, Generation: first.Generation},
				"older generation": {ProbeID: probeRegistryID1, OwnerID: probeRegistryID2, Generation: first.Generation - 1},
			} {
				if err := store.RecordConnectorContact(ctx, lease, domain.ProbeQueueReport{Running: replacement}); !errors.Is(err, ports.ErrConflict) {
					t.Fatalf("%s recorded evidence: %v", name, err)
				}
				mustUnchanged(t, name, want)
			}

			// Phase: release freezes the evidence, and the next acquisition
			// clears it so no generation inherits its predecessor's report.
			if err := store.SetConnectorConnected(ctx, first, false); err != nil {
				t.Fatal(err)
			}
			if err := store.ReleaseConnector(ctx, first); err != nil {
				t.Fatal(err)
			}
			mustUnchanged(t, "release", want)

			second, err := store.AcquireConnector(ctx, probeRegistryID1, probeRegistryID2)
			if err != nil || second.Generation != first.Generation+1 {
				t.Fatalf("reacquire: %+v %v", second, err)
			}
			if got = read(t, f.db); got.reported() {
				t.Fatalf("new generation inherited running-version evidence: %+v", got)
			}

			// Phase: the new generation records its own evidence, and the
			// superseded generation can never write again.
			rewindContact(t)
			next := domain.ProbeRunningVersion{AgentVersion: "0.8.0", StreamID: rotated, Generation: second.Generation}
			if err := store.RecordConnectorContact(ctx, second, domain.ProbeQueueReport{Running: next}); err != nil {
				t.Fatal(err)
			}
			got = read(t, f.db)
			if !got.reported() || got.version.String != "0.8.0" || got.stream.String != rotated || got.generation.Int64 != second.Generation {
				t.Fatalf("new generation evidence not stored: %+v", got)
			}
			want = got
			rewindContact(t)
			if err := store.RecordConnectorContact(ctx, first, domain.ProbeQueueReport{Running: replacement}); !errors.Is(err, ports.ErrConflict) {
				t.Fatalf("superseded generation recorded evidence: %v", err)
			}
			mustUnchanged(t, "superseded generation", want)

			// Phase: an expired lease cannot write evidence either.
			if _, err := f.db.ExecContext(ctx, "UPDATE probe_sessions SET lease_until = 1 WHERE probe_id = ?", probeRegistryID1); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordConnectorContact(ctx, second, domain.ProbeQueueReport{Running: next}); !errors.Is(err, ports.ErrConflict) {
				t.Fatalf("expired lease recorded evidence: %v", err)
			}
			mustUnchanged(t, "expired lease", want)

			// Phase: the evidence survives a restart (a fresh connection pool).
			var peer *bun.DB
			if engine == "sqlite" {
				peer, err = sqlite.NewDB(f.dsn)
			} else {
				peer, err = mariadb.NewDB(f.dsn)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = peer.Close() }()
			if got := read(t, peer); got.version != want.version || got.stream != want.stream || got.generation != want.generation {
				t.Fatalf("restart lost the evidence: %+v, want %+v", got, want)
			}
		})
	}
}

// TestProbeReportedRunningVersionEngineRejectsUnboundedText proves the schema
// itself refuses evidence the adapter would never write, so a direct writer
// cannot smuggle oversized build text past the durable bound.
func TestProbeReportedRunningVersionEngineRejectsUnboundedText(t *testing.T) {
	for _, engine := range []string{"sqlite", "mariadb"} {
		t.Run(engine, func(t *testing.T) {
			f := newProbeRegistryFixture(t, engine)
			f.remote(t, probeRegistryID1, "running-version-bound")
			ctx := context.Background()
			store := repository.NewProbeConnectorStore(f.db)
			if _, err := store.AcquireConnector(ctx, probeRegistryID1, probeRegistryID2); err != nil {
				t.Fatal(err)
			}
			over := strings.Repeat("a", domain.MaxReportedAgentVersionBytes+1)
			if _, err := f.db.ExecContext(ctx, "UPDATE probe_sessions SET reported_agent_version = ? WHERE probe_id = ?", over, probeRegistryID1); err == nil {
				t.Fatal("schema accepted oversized build text")
			}
			if _, err := f.db.ExecContext(ctx, "UPDATE probe_sessions SET reported_agent_version = '' WHERE probe_id = ?", probeRegistryID1); err == nil {
				t.Fatal("schema accepted empty build text")
			}
			if _, err := f.db.ExecContext(ctx, "UPDATE probe_sessions SET reported_generation = 0 WHERE probe_id = ?", probeRegistryID1); err == nil {
				t.Fatal("schema accepted generation zero")
			}
		})
	}
}
