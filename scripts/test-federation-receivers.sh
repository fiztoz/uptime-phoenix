#!/usr/bin/env bash
# Cross-repo acceptance for the pinned, read-only ECS and Kafka MCP tools.
set -euo pipefail

if [[ $# -ne 2 ]]; then
  printf 'Usage: bash %s /path/to/ecs-phoenix-ext /path/to/kafka-phoenix-ext\n' "$0" >&2
  exit 2
fi
root=$(cd -- "$(dirname -- "$0")/.." && pwd -P)
verify_revision() {
  local dir=$1 expected=$2 role=$3
  local head
  head=$(git -C "$dir" rev-parse --verify HEAD)
  if [[ "$head" != "$expected" || -n $(git -C "$dir" status --porcelain) ]]; then
    printf '%s requires a clean checkout at %s (found %s); nothing was changed.\n' "$role" "$expected" "$head" >&2
    return 2
  fi
}
ecs=$(cd -- "$1" && pwd -P)
kafka=$(cd -- "$2" && pwd -P)
verify_revision "$ecs" 381dba165885a9ed2c682d853f7cd4920626921b ECS
verify_revision "$kafka" 204891a9cdc5809e9e4fdfc8b52285f0f2962836 Kafka

umask 077
scratch=$(mktemp -d "${TMPDIR:-/tmp}/phoenix-federation.XXXXXX")
export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local PHOENIX_FEDERATION_FIXTURE_DIR="$scratch"

cleanup() {
  local status=$?
  trap - EXIT
  touch "$scratch/stop"
  if [[ -n ${ecs_pid:-} ]]; then wait "$ecs_pid" || status=1; fi
  if [[ -n ${kafka_pid:-} ]]; then wait "$kafka_pid" || status=1; fi
  if [[ "$status" -eq 0 ]]; then
    rm -rf -- "$scratch"
  else
    printf 'Federation receiver gate did not pass. Fixture logs: %s\n' "$scratch" >&2
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

make_overlay() {
  local receiver=$1 fixture=$2 manifest=$3
  python3 -c 'import json, sys; print(json.dumps({"Replace": {sys.argv[1]: sys.argv[2]}}))' \
    "$receiver/internal/http/phoenix_federation_gate_overlay_test.go" "$fixture" > "$manifest"
}
make_overlay "$ecs" "$root/scripts/testdata/federation/ecs_receiver_test.go" "$scratch/ecs.json"
make_overlay "$kafka" "$root/scripts/testdata/federation/kafka_receiver_test.go" "$scratch/kafka.json"
(cd -- "$ecs" && go test -mod=readonly -overlay "$scratch/ecs.json" -count=1 -timeout=2m -v -run '^TestServeFederationECSFixture$' ./internal/http) > "$scratch/ecs.log" 2>&1 &
ecs_pid=$!
(cd -- "$kafka" && go test -mod=readonly -overlay "$scratch/kafka.json" -count=1 -timeout=2m -v -run '^TestServeFederationKafkaFixture$' ./internal/http) > "$scratch/kafka.log" 2>&1 &
kafka_pid=$!

for ((i = 0; i < 240; i++)); do
  if [[ -s "$scratch/ecs.address" && -s "$scratch/kafka.address" ]]; then break; fi
  if ! kill -0 "$ecs_pid" 2>/dev/null || ! kill -0 "$kafka_pid" 2>/dev/null; then break; fi
  sleep 0.25
done
if [[ ! -s "$scratch/ecs.address" || ! -s "$scratch/kafka.address" ]]; then
  printf 'Both receiver listeners are required; ensure pinned checkouts and the local Go module cache are ready.\n' >&2
  exit 1
fi

cd -- "$root"
go test -mod=readonly -race -count=1 -timeout=45s -v -run '^TestFederation(Rollback)?RealReceivers$' \
  ./internal/adapters/mcp ./internal/adapters/http > "$scratch/phoenix.log" 2>&1
# A green command with no matched test or a skipped fixture is not evidence.
grep -q '^--- PASS: TestFederationRealReceivers ' "$scratch/phoenix.log"
grep -q '^--- PASS: TestFederationRollbackRealReceivers ' "$scratch/phoenix.log"
touch "$scratch/stop"
wait "$ecs_pid"; unset ecs_pid
wait "$kafka_pid"; unset kafka_pid
grep -q '^--- PASS: TestServeFederationECSFixture ' "$scratch/ecs.log"
grep -q '^--- PASS: TestServeFederationKafkaFixture ' "$scratch/kafka.log"
for log in ecs kafka phoenix; do grep '^--- PASS:' "$scratch/$log.log"; done
