package repository_test

import (
	"context"
	"strings"
	"testing"

	"github.com/uptrace/bun"

	"github.com/fiztoz/uptime-phoenix/internal/adapters/repository"
)

// fasterWriter commits a change of its own right before the next receipts are stored.
type fasterWriter struct {
	t     *testing.T
	other *bun.DB
	times int
}

func (w *fasterWriter) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if w.times > 0 && strings.HasPrefix(event.Query, "INSERT INTO") && strings.Contains(event.Query, "probe_host_preflights") {
		w.times--
		if _, err := w.other.ExecContext(w.t.Context(), "UPDATE probe_local_sequence SET last_seq = last_seq + 1"); err != nil {
			w.t.Errorf("other writer: %v", err)
		}
	}
	return ctx
}

func (w *fasterWriter) AfterQuery(context.Context, *bun.QueryEvent) {}

// A busy hub stores something every moment. With SQLite, a transaction that reads first
// then loses against every other writer.
func TestPreflightIsCreatedOnABusyHub(t *testing.T) {
	f := newProbeRegistryFixture(t, "sqlite")
	writer := &fasterWriter{t: t, other: m8SecondPreflightDB(t, f), times: 6}
	attachInPlaceQueryHook(f.db, writer)
	op, created, err := repository.NewProbePreflightStore(f.db).CreatePreflight(t.Context(), m8PreflightIdentity(m8PreflightOp5), m8PreflightOwnerA)
	if err != nil || !created || op == nil {
		t.Fatalf("created = %v, %v", created, err)
	}
	if writer.times != 0 {
		t.Fatalf("the other writer was not faster %d times", writer.times)
	}
}
