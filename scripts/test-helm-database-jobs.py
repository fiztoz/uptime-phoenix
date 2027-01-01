"""Run the shell of the partition and rollup CronJobs against a stand-in database.

The stand-in keeps the rules that matter here: MariaDB refuses a partition after
MAXVALUE and bounds that do not increase, and a repeated key replaces the row.
internal/adapters/repository/chart_jobs_test.go runs the same files on MariaDB.
"""
import json
import os
import re
import sqlite3
import subprocess
import sys
import tempfile
import textwrap
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

CHART = "charts/uptime-phoenix"
MAX = "MAXVALUE"

DATE = """#!/bin/sh
# "date" at a fixed time, unless the caller names a time itself.
case " $* " in
  *" -d "*) exec %s "$@" ;;
  *) exec %s -d "$FAKE_NOW" "$@" ;;
esac
"""


def job_script(name):
    result = subprocess.run(
        ["helm", "template", "test", CHART, "-s", "templates/cronjob-%s.yaml" % name,
         "--set", "database.engine=mariadb", "--set", "mariadb.enabled=true",
         "--set", "cronJobs.%s.enabled=true" % name],
        text=True, capture_output=True, check=False)
    if result.returncode:
        raise AssertionError(result.stderr)
    lines = result.stdout.splitlines()
    start = next(i for i, line in enumerate(lines) if line.strip() == "- |") + 1
    indent = len(lines[start]) - len(lines[start].lstrip())
    body = []
    for line in lines[start:]:
        if line.strip() and len(line) - len(line.lstrip()) < indent:
            break
        body.append(line)
    return textwrap.dedent("\n".join(body)) + "\n"


class Job(unittest.TestCase):
    name = ""

    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.dir = Path(folder.name)
        real = subprocess.run(["sh", "-c", "command -v date"], text=True, capture_output=True, check=True).stdout.strip()
        self.command("date", DATE % (real, real))
        for name in ("mariadb", "mariadb-dump", "mariadb-admin"):
            self.command(name, '#!/bin/sh\nexec "%s" "%s" --client "$@"\n' % (sys.executable, os.path.abspath(__file__)))
        (self.dir / "password").write_text("ci")
        script = job_script(self.name)
        self.script = re.sub(r"/etc/db-creds/[\w-]+", str(self.dir / "password"), script)

    def command(self, name, text):
        path = self.dir / name
        path.write_text(text)
        path.chmod(0o755)

    def run_job(self, now, **env):
        return subprocess.run(
            ["sh", "-c", self.script], text=True, capture_output=True, check=False,
            env={**os.environ, "PATH": "%s:%s" % (self.dir, os.environ["PATH"]), "FAKE_NOW": now, "JOB_STATE": str(self.dir),
                 "DB_HOST": "db", "DB_USER": "root", "DB_PASSWORD": "ci", "DB_NAME": "phoenix", **env})


def months(first, last):
    year, month = int(first[:4]), int(first[4:])
    while "%04d%02d" % (year, month) <= last:
        following = (year + 1, 1) if month == 12 else (year, month + 1)
        yield "p%04d%02d" % (year, month), "%04d-%02d-01 00:00:00" % following
        year, month = following


class PartitionJob(Job):
    name = "partition"

    def setUp(self):
        super().setUp()
        # What migration 001 creates.
        self.layout([*months("202606", "202706"), ("pmax", MAX)])

    def layout(self, partitions=None):
        path = self.dir / "partitions.json"
        if partitions is not None:
            path.write_text(json.dumps(partitions))
        return [tuple(p) for p in json.loads(path.read_text())]

    def run_ok(self, now, **env):
        result = self.run_job(now, **{"RETENTION_MONTHS": "12", **env})
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result.stdout

    def test_every_month_from_now_on(self):
        for now, _ in months("202701", "202903"):
            at = "%s-%s-01 03:00:00 UTC" % (now[1:5], now[5:])
            self.run_ok(at, RETENTION_MONTHS="120")
            following = datetime.strptime(now[1:], "%Y%m") + timedelta(days=45)
            self.assertIn(following.strftime("p%Y%m"), dict(self.layout()), "no partition for the month after " + now)
            self.assertEqual(self.layout()[-1], ("pmax", MAX))
        # Each name holds its own month, as in the migration.
        self.assertEqual(self.layout()[:-1], list(months("202606", "202906")))

    def test_repeat_changes_nothing(self):
        self.run_ok("2027-06-01 03:00:00 UTC")
        once = self.layout()
        self.run_ok("2027-06-01 03:00:00 UTC")
        self.assertEqual(self.layout(), once)

    def test_catches_up_after_missed_runs(self):
        self.run_ok("2028-02-01 03:00:00 UTC", RETENTION_MONTHS="120")
        self.assertEqual(self.layout(), [*months("202606", "202805"), ("pmax", MAX)])

    def test_layout_without_open_end(self):
        self.layout(list(months("202606", "202706")))
        self.run_ok("2027-06-01 03:00:00 UTC")
        self.assertEqual(self.layout(), list(months("202606", "202709")))

    def test_drops_only_what_is_past_retention(self):
        self.run_ok("2027-06-01 03:00:00 UTC")
        self.assertEqual(self.layout()[0][0], "p202606")
        self.run_ok("2027-08-01 03:00:00 UTC")
        self.assertEqual(self.layout()[0][0], "p202608")
        self.assertEqual(self.layout()[-1], ("pmax", MAX))

    def test_table_without_partitions_is_an_error(self):
        self.layout([])
        self.assertNotEqual(self.run_job("2027-06-01 03:00:00 UTC", RETENTION_MONTHS="12").returncode, 0)


COLUMNS = ("up_count", "down_count", "pending_count", "maint_count", "unknown_count",
           "avg_ping", "min_ping", "max_ping", "ping_count", "total_checks")


class RollupJob(Job):
    name = "rollup"

    def setUp(self):
        super().setUp()
        self.db = sqlite3.connect(self.dir / "checks.db", isolation_level=None)
        self.addCleanup(self.db.close)
        self.db.execute("PRAGMA synchronous = OFF")
        self.db.execute("CREATE TABLE heartbeats (monitor_id INT, probe_id TEXT DEFAULT 'local', status INT, time TEXT, ping INT)")
        for table in ("heartbeat_1m", "heartbeat_1h", "heartbeat_1d"):
            self.db.execute(
                "CREATE TABLE %s (monitor_id INT, probe_id TEXT NOT NULL DEFAULT 'local', bucket TEXT, %s,"
                " history_managed INT NOT NULL DEFAULT 0, UNIQUE (monitor_id, probe_id, bucket))"
                % (table, ", ".join(c + " NOT NULL DEFAULT 0" for c in COLUMNS)))

    def check(self, at, status=1, ping=10, probe="local"):
        self.db.execute("INSERT INTO heartbeats VALUES (1, ?, ?, ?, ?)", (probe, status, at, ping))

    def rows(self, table):
        return {(probe, bucket): dict(zip(COLUMNS, values)) for probe, bucket, *values in self.db.execute(
            "SELECT probe_id, bucket, %s FROM %s ORDER BY probe_id, bucket" % (", ".join(COLUMNS), table))}

    def run_ok(self, now):
        result = self.run_job(now)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def each_minute(self, start, minutes, **kwargs):
        first = datetime.fromisoformat(start)
        for i in range(minutes):
            self.check((first + timedelta(minutes=i, seconds=5)).strftime("%Y-%m-%d %H:%M:%S"), **kwargs)

    def test_hours_are_complete(self):
        self.each_minute("2027-01-02 08:00:00", 4 * 60)
        for _ in range(2):
            self.run_ok("2027-01-02 12:00:07 UTC")
            totals = {bucket: row["total_checks"] for (_, bucket), row in self.rows("heartbeat_1h").items()}
            self.assertEqual(totals, {"2027-01-02 %02d:00:00" % h: 60 for h in (9, 10, 11)})

    def test_minutes_are_complete(self):
        for second in ("05", "55"):
            for minute in range(55, 60):
                self.check("2027-01-02 11:%d:%s" % (minute, second))
        self.run_ok("2027-01-02 12:00:30 UTC")
        totals = {bucket[11:16]: row["total_checks"] for (_, bucket), row in self.rows("heartbeat_1m").items()}
        self.assertEqual(totals, {"11:57": 2, "11:58": 2, "11:59": 2})

    def test_days_are_complete(self):
        self.each_minute("2026-12-31 00:00:00", 2 * 24 * 60 + 5)
        self.run_ok("2027-01-02 00:05:20 UTC")
        totals = {bucket: row["total_checks"] for (_, bucket), row in self.rows("heartbeat_1d").items()}
        self.assertEqual(totals, {"2026-12-31 00:00:00": 1440, "2027-01-01 00:00:00": 1440})

    def test_same_values_as_the_hub(self):
        self.check("2027-01-02 11:10:00", ping=10)
        self.check("2027-01-02 11:20:00", ping=30)
        self.check("2027-01-02 11:30:00", status=0, ping=0)  # No latency measured.
        self.check("2027-01-02 11:40:00", status=4, ping=0)
        self.check("2027-01-02 11:10:00", ping=100, probe="region")
        self.run_ok("2027-01-02 12:00:07 UTC")
        bucket = "2027-01-02 11:00:00"
        empty = dict.fromkeys(COLUMNS, 0)
        self.assertEqual(self.rows("heartbeat_1h"), {
            ("local", bucket): {**empty, "up_count": 2, "down_count": 1, "unknown_count": 1, "avg_ping": 20,
                                "min_ping": 10, "max_ping": 30, "ping_count": 2, "total_checks": 4},
            ("region", bucket): {**empty, "up_count": 1, "avg_ping": 100, "min_ping": 100, "max_ping": 100,
                                 "ping_count": 1, "total_checks": 1},
        })

    def test_keeps_rows_it_cannot_recompute(self):
        insert = "INSERT INTO heartbeat_1h (monitor_id, bucket, up_count, total_checks, history_managed) VALUES (1, ?, ?, ?, ?)"
        self.db.execute(insert, ("2027-01-02 10:00:00", 60, 60, 0))  # Retention deleted most checks since.
        self.db.execute(insert, ("2027-01-02 11:00:00", 1, 1, 1))    # The region history owns this row.
        self.check("2027-01-02 10:59:00")
        self.each_minute("2027-01-02 11:00:00", 5)
        self.run_ok("2027-01-02 12:00:07 UTC")
        self.assertEqual([row["up_count"] for row in self.rows("heartbeat_1h").values()], [60, 1])


def partition_client(sql, state):
    path = state / "partitions.json"
    parts = [tuple(p) for p in json.loads(path.read_text())]
    named = re.findall(r"PARTITION (\w+) VALUES LESS THAN \(?(?:UNIX_TIMESTAMP\('([^']+)'\)|MAXVALUE)", sql)
    named = [(name, bound or MAX) for name, bound in named]
    if re.search(r"ALTER TABLE heartbeats (ADD|REORGANIZE)", sql):
        gone = re.search(r"REORGANIZE PARTITION (\w+) INTO", sql)
        if gone:
            if parts[-1][0] != gone[1] or named[-1][1] != parts[-1][1]:
                raise SystemExit("ERROR 1520: reorganize must keep the total range")
            parts.pop()
        elif parts and parts[-1][1] == MAX:
            raise SystemExit("ERROR 1481: MAXVALUE can only be used in last partition definition")
        parts += named
        bounds = [bound for _, bound in parts]
        if bounds != sorted(set(bounds)) or len(dict(parts)) != len(parts):  # "M" sorts after digits.
            raise SystemExit("ERROR 1493: VALUES LESS THAN value must be strictly increasing for each partition")
        path.write_text(json.dumps(parts))
    elif "DROP PARTITION" in sql:
        name = sql.split()[-1]
        path.write_text(json.dumps([p for p in parts if p[0] != name]))
    elif "COUNT(*)" in sql:
        print(sum(name == re.search(r"PARTITION_NAME='(\w+)'", sql)[1] for name, _ in parts))
    elif "MAX(CAST(PARTITION_DESCRIPTION" in sql:
        bounds = [bound for _, bound in parts if bound != MAX]
        print((datetime.fromisoformat(max(bounds)) + timedelta(days=14)).strftime("%Y%m") if bounds else "")
    elif "PARTITION_DESCRIPTION = 'MAXVALUE'" in sql:
        print("\n".join(name for name, bound in parts if bound == MAX))
    else:
        cutoff = re.search(r"PARTITION_NAME < '(\w+)'", sql)[1]
        print("\n".join(name for name, _ in parts if name < cutoff))


def rollup_client(sql, state):
    db = sqlite3.connect(state / "checks.db", isolation_level=None)
    now = datetime.strptime(os.environ["FAKE_NOW"], "%Y-%m-%d %H:%M:%S %Z").replace(tzinfo=timezone.utc)

    def ago(text, count, unit):
        at = datetime.fromisoformat(text) - timedelta(**{unit.lower() + "s": count})
        return at.strftime("%Y-%m-%d %H:%M:%S")

    db.create_function("DATE_FORMAT", 2, lambda text, layout: datetime.fromisoformat(text).strftime(
        layout.replace("%i", "%M")))  # MariaDB writes minutes as %i.
    db.create_function("DAY_OF", 1, lambda text: text[:10] + " 00:00:00")
    db.create_function("AGO", 3, ago)
    db.create_function("TIMESTAMP", 1, lambda text: text)
    sql = sql.replace("NOW()", "'%s'" % now.strftime("%Y-%m-%d %H:%M:%S"))
    sql = sql.replace("CURDATE()", "'%s 00:00:00'" % now.strftime("%Y-%m-%d"))
    sql = re.sub(r"\bDATE\(time\)", "DAY_OF(time)", sql)
    sql = re.sub(r"(TIMESTAMP\('[^']+'\)|'[^']+') - INTERVAL (\d+) (\w+)", r"AGO(\1, \2, '\3')", sql)
    sql = re.sub(r"\bVALUES\((\w+)\)", r"excluded.\1", sql).replace("= IF(", "= iif(")
    sql = sql.replace("ON DUPLICATE KEY UPDATE", "ON CONFLICT (monitor_id, probe_id, bucket) DO UPDATE SET")
    for row in db.execute(sql):
        print(*row, sep="\t")


if __name__ == "__main__":
    if sys.argv[1:2] == ["--client"]:
        statement = sys.argv[sys.argv.index("-e") + 1]
        folder = Path(os.environ["JOB_STATE"])
        (partition_client if (folder / "partitions.json").exists() else rollup_client)(statement, folder)
    else:
        unittest.main()
