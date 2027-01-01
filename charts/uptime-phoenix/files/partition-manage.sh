# Keeps the monthly partitions of the MariaDB table "heartbeats". Safe to repeat.
# Needs DB_CLIENT, DB_HOST, DB_USER, DB_NAME, MYSQL_PWD and RETENTION_MONTHS.
#
# Partition pYYYYMM holds the checks of that month. The last one, pmax, has no
# upper bound and takes every later check, so a new month has to be split off
# from it. ADD PARTITION is refused while pmax exists.
set -eu

# Later months that always have their partition. While pmax is still empty,
# splitting it copies nothing, and a few failed runs do no harm.
MONTHS_AHEAD=3

db_query() {
  "$DB_CLIENT" -h "$DB_HOST" -u "$DB_USER" "$DB_NAME" -N -e "$1"
}

# A month is counted as year * 12 + (month - 1).
month_number() {
  _month=${1#????}
  echo $((${1%??} * 12 + ${_month#0} - 1))
}
month_name() {
  printf '%04d%02d' $(($1 / 12)) $(($1 % 12 + 1))
}
month_start() {
  printf '%04d-%02d-01 00:00:00' $(($1 / 12)) $(($1 % 12 + 1))
}

this_month=$(month_number "$(date -u +%Y%m)")
partitions="information_schema.PARTITIONS WHERE TABLE_SCHEMA='${DB_NAME}' AND TABLE_NAME='heartbeats'"

# The highest bound is the first day of the first month without a partition. Two
# weeks later is in the same month, also when the server's time zone has changed.
next=$(db_query "SELECT COALESCE(DATE_FORMAT(FROM_UNIXTIME(MAX(CAST(PARTITION_DESCRIPTION AS UNSIGNED)) + 14 * 86400), '%Y%m'), '') FROM ${partitions} AND PARTITION_DESCRIPTION <> 'MAXVALUE'")
if [ -z "$next" ]; then
  echo "ERROR: table heartbeats in ${DB_NAME} has no monthly partitions" >&2
  exit 1
fi
open_end=$(db_query "SELECT PARTITION_NAME FROM ${partitions} AND PARTITION_DESCRIPTION = 'MAXVALUE'")

month=$(month_number "$next")
added=""
while [ "$month" -le $((this_month + MONTHS_AHEAD)) ]; do
  added="${added}${added:+, }PARTITION p$(month_name "$month") VALUES LESS THAN (UNIX_TIMESTAMP('$(month_start $((month + 1)))'))"
  month=$((month + 1))
done
if [ -z "$added" ]; then
  echo "partitions are complete up to p$(month_name $((month - 1)))"
elif [ -n "$open_end" ]; then
  # Rows that are already in pmax move to the partition of their month.
  db_query "ALTER TABLE heartbeats REORGANIZE PARTITION ${open_end} INTO (${added}, PARTITION ${open_end} VALUES LESS THAN MAXVALUE)"
  echo "added partitions up to p$(month_name $((month - 1)))"
else
  db_query "ALTER TABLE heartbeats ADD PARTITION (${added})"
  echo "added partitions up to p$(month_name $((month - 1)))"
fi

cutoff="p$(month_name $((this_month - RETENTION_MONTHS)))"
expired=$(db_query "SELECT PARTITION_NAME FROM ${partitions} AND PARTITION_NAME REGEXP '^p[0-9]{6}\$' AND PARTITION_NAME < '${cutoff}'")
for old in $expired; do
  db_query "ALTER TABLE heartbeats DROP PARTITION ${old}"
  echo "dropped ${old}"
done
