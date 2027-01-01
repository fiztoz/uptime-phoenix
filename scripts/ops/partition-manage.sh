#!/bin/sh
# Monthly heartbeats partition maintenance for MariaDB, outside Kubernetes.
# The Helm CronJob runs the same file.
# Requires: mariadb or mysql client, DB_HOST, DB_USER, DB_PASSWORD, DB_NAME
set -eu

RETENTION_MONTHS="${RETENTION_MONTHS:-12}"

if [ -z "${DB_HOST:-}" ] || [ -z "${DB_USER:-}" ] || [ -z "${DB_PASSWORD:-}" ]; then
  echo "partition-manage: missing DB_HOST, DB_USER, or DB_PASSWORD" >&2
  exit 1
fi

DB_NAME="${DB_NAME:-phoenix}"
DB_CLIENT=$(command -v mariadb || command -v mysql)
export MYSQL_PWD="${DB_PASSWORD}"

. "$(dirname "$0")/../../charts/uptime-phoenix/files/partition-manage.sh"
