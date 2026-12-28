package repository_test

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
	"github.com/fiztoz/uptime-phoenix/internal/core/services"
)

// A database that was created with latin1 has no room for U+FFFD. Bytes that cannot be
// stored must not cost the result of the check there either.
func TestLatin1DatabaseStoresStrangeText(t *testing.T) {
	dsn := os.Getenv("TEST_MARIADB_DSN")
	if dsn == "" {
		t.Skip("TEST_MARIADB_DSN is unset; skipping latin1 MariaDB contract")
	}
	validateMariaDBDSN(t, dsn)
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	cfg.DBName = fmt.Sprintf("phoenix_migration_%x", time.Now().UnixNano())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE `"+cfg.DBName+"` CHARACTER SET latin1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE `" + cfg.DBName + "`") })
	t.Setenv("TEST_MARIADB_DSN", cfg.FormatDSN())

	f := newProbeRegistryFixture(t, "mariadb")
	m := &domain.Monitor{UserID: f.user(t), Name: "latin1", Type: "http", Active: true, Interval: 60, Config: map[string]any{}}
	if err := newEngineMonitorRepo(f).Create(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	beats := newEngineHeartbeatRepo(f)
	svc := services.NewHeartbeatService(beats, silentBus{})
	svc.SetRegionalRecorder(f.assignments, f.localHeartbeat)
	if err := svc.Record(t.Context(), m, ports.CheckResult{Status: domain.StatusUp, Message: "a\x00b\xff"}); err != nil {
		t.Fatal(err)
	}
	last, err := beats.GetLatest(t.Context(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if last.Msg != "a?b?" {
		t.Fatalf("stored message: %q", last.Msg)
	}
}
