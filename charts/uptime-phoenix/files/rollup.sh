# Recomputes the 1m/1h/1d rollups of the last buckets from the raw checks of the
# MariaDB table "heartbeats". Safe to repeat.
# Needs DB_HOST, DB_USER, DB_NAME, MYSQL_PWD and a "mysql" command.
set -eu

# One instant for the whole run. The rows hold UTC, NOW() follows the server.
minute=$(date -u '+%Y-%m-%d %H:%M:00')
hour="${minute%:??:00}:00:00"
day="${minute% *} 00:00:00"

run_sql() {
  mysql -h "$DB_HOST" -u "$DB_USER" "$DB_NAME" -e "$1"
}

# First TCP attempt from a new Pod often returns 2002/115.
i=1
while ! run_sql 'SELECT 1' >/dev/null 2>&1; do
  if [ "$i" -eq 8 ]; then
    echo "ERROR: $DB_HOST never accepted an authenticated connection as $DB_USER" >&2
    exit 1
  fi
  sleep 2
  i=$((i+1))
done

# Keep a row that the region history owns, and one that counted more checks than
# are left: retention deleted some of them. MariaDB assigns from left to right,
# so total_checks, which this compares, has to be the last column.
keep="history_managed OR VALUES(total_checks) < total_checks"
updates=""
for column in up_count down_count pending_count maint_count unknown_count avg_ping min_ping max_ping ping_count total_checks; do
  updates="${updates}${updates:+, }${column} = IF(${keep}, ${column}, VALUES(${column}))"
done

# rollup TABLE BUCKET_FORMAT FROM TO
# FROM and TO must be bounds of a bucket. A part of a bucket would replace the
# values of the whole one. The columns have the meaning that the hub gives them:
# one row per region, and a latency of 0 is "not measured".
rollup() {
  run_sql "
    INSERT INTO $1 (monitor_id, probe_id, bucket, up_count, down_count, pending_count, maint_count, unknown_count, avg_ping, min_ping, max_ping, ping_count, total_checks)
    SELECT
      monitor_id,
      probe_id,
      DATE_FORMAT(time, '$2') AS bucket,
      SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END) AS up_count,
      SUM(CASE WHEN status = 0 THEN 1 ELSE 0 END) AS down_count,
      SUM(CASE WHEN status = 2 THEN 1 ELSE 0 END) AS pending_count,
      SUM(CASE WHEN status = 3 THEN 1 ELSE 0 END) AS maint_count,
      SUM(CASE WHEN status = 4 THEN 1 ELSE 0 END) AS unknown_count,
      COALESCE(AVG(CASE WHEN ping > 0 THEN ping END), 0) AS avg_ping,
      COALESCE(MIN(CASE WHEN ping > 0 THEN ping END), 0) AS min_ping,
      COALESCE(MAX(CASE WHEN ping > 0 THEN ping END), 0) AS max_ping,
      SUM(CASE WHEN ping > 0 THEN 1 ELSE 0 END) AS ping_count,
      COUNT(*) AS total_checks
    FROM heartbeats
    WHERE time >= $3 AND time < $4
    GROUP BY monitor_id, probe_id, DATE_FORMAT(time, '$2')
    ON DUPLICATE KEY UPDATE ${updates}
  "
  echo "$1 done"
}

rollup heartbeat_1m '%Y-%m-%d %H:%i:00' "TIMESTAMP('$minute') - INTERVAL 3 MINUTE" "TIMESTAMP('$minute')"
case "$minute" in
  *:00:00) rollup heartbeat_1h '%Y-%m-%d %H:00:00' "TIMESTAMP('$hour') - INTERVAL 3 HOUR" "TIMESTAMP('$hour')" ;;
  *" 00:05:00") rollup heartbeat_1d '%Y-%m-%d 00:00:00' "TIMESTAMP('$day') - INTERVAL 3 DAY" "TIMESTAMP('$day')" ;;
esac
echo "All rollups complete"
