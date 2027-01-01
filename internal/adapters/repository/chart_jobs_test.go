package repository_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/uptrace/bun"
)

// chartJob runs a maintenance script of the Helm chart against the test
// database. Its database client is a small script that hands each statement to
// this process, and its clock stands at now.
func chartJob(t *testing.T, db *bun.DB, script, now string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		statement, err := io.ReadAll(r.Body)
		if err == nil {
			err = runChartStatement(r.Context(), db, string(statement), w)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	var database string
	if err := db.QueryRowContext(t.Context(), "SELECT DATABASE()").Scan(&database); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	date, err := exec.LookPath("date")
	if err != nil {
		t.Fatal(err)
	}
	client := "#!/bin/sh\nfor last; do :; done\nexec curl -sS --fail-with-body --data-binary \"$last\" " + server.URL + "\n"
	for name, text := range map[string]string{
		"mysql": client, "mariadb": client,
		"date": fmt.Sprintf("#!/bin/sh\nexec %s -d '%s' \"$@\"\n", date, now),
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "sh", "../../../charts/uptime-phoenix/files/"+script)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "DB_CLIENT=mariadb",
		"DB_HOST=test", "DB_USER=test", "DB_NAME="+database, "RETENTION_MONTHS=1200")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

// runChartStatement prints rows as "mariadb -N" does, for one column.
func runChartStatement(ctx context.Context, db *bun.DB, statement string, out io.Writer) error {
	if !strings.HasPrefix(statement, "SELECT") {
		_, err := db.DB.ExecContext(ctx, statement)
		return err
	}
	rows, err := db.DB.QueryContext(ctx, statement)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, value); err != nil {
			return err
		}
	}
	return rows.Err()
}

func chartStrings(t *testing.T, db *bun.DB, query string, args ...any) []string {
	t.Helper()
	// A cleanup asks too, and the context of the test has ended by then.
	rows, err := db.DB.QueryContext(context.WithoutCancel(t.Context()), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestChartPartitionJobAddsMonths(t *testing.T) {
	f := newProbeRegistryFixture(t, "mariadb")
	layout := func() []string {
		t.Helper()
		return chartStrings(t, f.db, `SELECT PARTITION_NAME FROM information_schema.PARTITIONS
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'heartbeats' ORDER BY PARTITION_ORDINAL_POSITION`)
	}
	before := layout()
	if before[len(before)-1] != "pmax" || before[len(before)-2] != "p202706" {
		t.Fatalf("unexpected schema: %v", before)
	}
	t.Cleanup(func() {
		// Other tests use the same table.
		added := slices.DeleteFunc(layout(), func(name string) bool { return slices.Contains(before, name) })
		if len(added) == 0 {
			return
		}
		if _, err := f.db.DB.ExecContext(context.Background(), "ALTER TABLE heartbeats REORGANIZE PARTITION "+
			strings.Join(added, ", ")+", pmax INTO (PARTITION pmax VALUES LESS THAN MAXVALUE)"); err != nil {
			t.Errorf("restore partitions: %v", err)
		}
	})

	// Checks from before, between and after the months that are added late.
	times := []string{"2027-06-30 23:59:59", "2027-07-01 00:00:00", "2027-08-31 23:59:59", "2028-02-01 00:00:00"}
	monitorID := f.monitor(t)
	for _, at := range times {
		if _, err := f.db.DB.ExecContext(t.Context(), "INSERT INTO heartbeats (monitor_id, status, time) VALUES (?, 1, ?)", monitorID, at); err != nil {
			t.Fatal(err)
		}
	}
	want := slices.Concat(before[:len(before)-1], []string{"p202707", "p202708", "p202709", "p202710", "p202711", "p202712", "pmax"})
	for range 2 {
		chartJob(t, f.db, "partition-manage.sh", "2027-09-01 03:00:00 UTC")
		if got := layout(); !reflect.DeepEqual(got, want) {
			t.Fatalf("partitions = %v, want %v", got, want)
		}
	}
	for partition, at := range map[string]string{"p202706": times[0], "p202707": times[1], "p202708": times[2], "pmax": times[3]} {
		got := chartStrings(t, f.db, "SELECT DATE_FORMAT(time, '%Y-%m-%d %H:%i:%s') FROM heartbeats PARTITION ("+partition+")")
		if !reflect.DeepEqual(got, []string{at}) {
			t.Errorf("%s holds %v, want %s", partition, got, at)
		}
	}
}

func TestChartRollupJobKeepsWholeBuckets(t *testing.T) {
	f := newProbeRegistryFixture(t, "mariadb")
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := f.db.DB.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	monitorID := f.monitor(t)
	check := func(at string, status, ping int, probe string) {
		t.Helper()
		run("INSERT INTO heartbeats (monitor_id, probe_id, status, time, ping) VALUES (?, ?, ?, ?, ?)", monitorID, probe, status, at, ping)
	}
	for hour := range 4 {
		check(fmt.Sprintf("2027-01-02 %02d:00:05", 8+hour), 1, 10, "local")
		check(fmt.Sprintf("2027-01-02 %02d:30:00", 8+hour), 1, 30, "local")
		check(fmt.Sprintf("2027-01-02 %02d:59:59", 8+hour), 0, 0, "local")
	}
	check("2027-01-02 11:30:00", 4, 0, "region")
	// Retention deleted most checks of one hour, and the region history owns another.
	insert := "INSERT INTO heartbeat_1h (monitor_id, bucket, up_count, total_checks, history_managed) VALUES (?, ?, ?, ?, ?)"
	run(insert, monitorID, "2027-01-02 09:00:00", 60, 60, false)
	run(insert, monitorID, "2027-01-02 10:00:00", 1, 1, true)

	want := []string{
		"local 09 60/0/0 0/0/0 0 60",
		"local 10 1/0/0 0/0/0 0 1",
		"local 11 2/1/0 20/10/30 2 3",
		"region 11 0/0/1 0/0/0 0 1",
	}
	for range 2 {
		chartJob(t, f.db, "rollup.sh", "2027-01-02 12:00:07 UTC")
		got := chartStrings(t, f.db, `SELECT CONCAT(probe_id, ' ', DATE_FORMAT(bucket, '%H'), ' ', up_count, '/', down_count, '/', unknown_count, ' ',
			ROUND(COALESCE(avg_ping, 0)), '/', COALESCE(min_ping, 0), '/', COALESCE(max_ping, 0), ' ', ping_count, ' ', total_checks)
			FROM heartbeat_1h WHERE monitor_id = ? ORDER BY probe_id, bucket`, monitorID)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("hours = %q, want %q", got, want)
		}
	}
	for bucket, now := range map[string]string{"heartbeat_1m": "2027-01-02 12:02:30 UTC", "heartbeat_1d": "2027-01-03 00:05:30 UTC"} {
		chartJob(t, f.db, "rollup.sh", now)
		if got := chartStrings(t, f.db, "SELECT SUM(total_checks) FROM "+bucket+" WHERE probe_id = 'local'"); len(got) != 1 || got[0] == "0" {
			t.Errorf("%s is empty: %v", bucket, got)
		}
	}
}
